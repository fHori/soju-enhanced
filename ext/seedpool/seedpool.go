package seedpool

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/ext"
	"codeberg.org/emersion/soju/xirc"
)

// EnhancedCap is the vendor IRCv3 capability name for SeedPool group support.
const EnhancedCap = "seedpool/enhanced"

const stateKey = "seedpool/groups"

func init() {
	ext.Register(&extension{})
}

// GroupJSON represents a single group entry in an SPGROUPS payload.
type GroupJSON struct {
	Name     string   `json:"name"`
	Position int      `json:"position"`
	Users    []string `json:"users"`
}

// GroupsPayload represents the JSON payload of an SPGROUPS command.
type GroupsPayload struct {
	Groups []GroupJSON `json:"groups"`
}

type extension struct{}

func (e *extension) Name() string {
	return "seedpool"
}

func (e *extension) Caps() []string {
	return []string{EnhancedCap}
}

func (e *extension) HandleUpstream(ctx context.Context, uc ext.Upstream, downstreamID uint64, msg *irc.Message) (bool, error) {
	switch msg.Command {
	case "SPGROUPS":
		if len(msg.Params) < 2 {
			return true, fmt.Errorf("need more params for %s", msg.Command)
		}
		channel, payload := msg.Params[0], msg.Params[1]

		ch := uc.Channel(channel)
		if ch == nil {
			uc.ForEachDownstreamByID(downstreamID, func(dc ext.Downstream) {
				if dc.HasCap(EnhancedCap) {
					dc.SendMessage(ctx, msg)
				}
			})
			return true, nil
		}

		groups, err := parseChannelGroups(msg.Prefix, payload, uc.CaseMapping())
		if err != nil {
			uc.Logf("failed to parse SPGROUPS for %q: %v", channel, err)
			return true, nil
		}
		ch.SetState(stateKey, groups)

		ext.ForwardCapMessage(ctx, uc, channel, EnhancedCap, msg)
		return true, nil

	case "SPJOIN":
		if len(msg.Params) < 3 {
			return true, fmt.Errorf("need more params for %s", msg.Command)
		}
		channel, nick, group := msg.Params[0], msg.Params[1], msg.Params[2]

		ch := uc.Channel(channel)
		if ch == nil {
			return true, nil
		}

		groups := getChannelGroups(ch)
		if groups == nil {
			groups = newChannelGroups(msg.Prefix, uc.CaseMapping())
			ch.SetState(stateKey, groups)
		}
		groups.setMember(msg.Prefix, nick, group)

		ext.ForwardCapMessage(ctx, uc, channel, EnhancedCap, msg)
		return true, nil
	}
	return false, nil
}

func (e *extension) OnSendNames(ctx context.Context, dc ext.Downstream, ch ext.Channel) {
	if !dc.HasCap(EnhancedCap) {
		return
	}
	groups := getChannelGroups(ch)
	if groups == nil {
		return
	}
	msg, err := groups.toMessage(ch.Name(), ch.ServerPrefix())
	if err != nil {
		dc.Logf("failed to build SPGROUPS for %q: %v", ch.Name(), err)
		return
	}
	dc.SendMessage(ctx, msg)
}

func (e *extension) OnNick(ch ext.Channel, oldNick, newNick string) {
	getChannelGroups(ch).renameNick(oldNick, newNick)
}

func (e *extension) OnRemoveMember(ch ext.Channel, nick string) {
	getChannelGroups(ch).removeNick(nick)
}

func (e *extension) OnCaseMapping(ch ext.Channel, cm xirc.CaseMapping) {
	getChannelGroups(ch).setCaseMapping(cm)
}

func getChannelGroups(ch ext.Channel) *channelGroups {
	if ch == nil {
		return nil
	}
	v, _ := ch.GetState(stateKey).(*channelGroups)
	return v
}

type channelGroups struct {
	prefix    *irc.Prefix
	positions map[string]int
	members   xirc.CaseMappingMap[string]
	casemap   xirc.CaseMapping
}

func cloneServicePrefix(prefix *irc.Prefix) *irc.Prefix {
	if prefix == nil || prefix.Name == "" {
		return nil
	}
	return &irc.Prefix{Name: prefix.Name}
}

func newChannelGroups(prefix *irc.Prefix, cm xirc.CaseMapping) *channelGroups {
	return &channelGroups{
		prefix:    cloneServicePrefix(prefix),
		positions: make(map[string]int),
		members:   xirc.NewCaseMappingMap[string](cm),
		casemap:   cm,
	}
}

func parseChannelGroups(prefix *irc.Prefix, payload string, cm xirc.CaseMapping) (*channelGroups, error) {
	var parsed GroupsPayload
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		return nil, err
	}
	if parsed.Groups == nil {
		return nil, fmt.Errorf("missing groups field in SPGROUPS payload")
	}

	g := newChannelGroups(prefix, cm)
	for _, group := range parsed.Groups {
		g.positions[group.Name] = group.Position
		for _, nick := range group.Users {
			if nick == "" {
				continue
			}
			g.members.Del(nick)
			g.members.Set(nick, group.Name)
		}
	}
	return g, nil
}

func (g *channelGroups) setMember(prefix *irc.Prefix, nick, group string) {
	if g == nil || nick == "" || group == "" {
		return
	}
	if g.prefix == nil {
		g.prefix = cloneServicePrefix(prefix)
	}
	if _, ok := g.positions[group]; !ok {
		pos := 0
		if len(g.positions) > 0 {
			first := true
			for _, p := range g.positions {
				if first || p-1 < pos {
					pos = p - 1
					first = false
				}
			}
		}
		g.positions[group] = pos
	}
	g.members.Del(nick)
	g.members.Set(nick, group)
}

func (g *channelGroups) removeNick(nick string) {
	if g == nil {
		return
	}
	g.members.Del(nick)
}

func (g *channelGroups) renameNick(oldNick, newNick string) {
	if g == nil {
		return
	}
	if group := g.members.Get(oldNick); group != "" {
		g.members.Del(oldNick)
		g.members.Set(newNick, group)
	}
}

func (g *channelGroups) setCaseMapping(cm xirc.CaseMapping) {
	if g == nil {
		return
	}
	g.casemap = cm
	g.members.SetCaseMapping(cm)
}

func (g *channelGroups) toMessage(channel string, fallbackPrefix *irc.Prefix) (*irc.Message, error) {
	byGroup := make(map[string][]string)
	g.members.ForEach(func(nick, group string) {
		byGroup[group] = append(byGroup[group], nick)
	})

	groups := make([]GroupJSON, 0, len(byGroup))
	for name, users := range byGroup {
		sort.Strings(users)
		groups = append(groups, GroupJSON{
			Name:     name,
			Position: g.positions[name],
			Users:    users,
		})
	}

	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Position != groups[j].Position {
			return groups[i].Position > groups[j].Position
		}
		return groups[i].Name < groups[j].Name
	})

	data, err := json.Marshal(GroupsPayload{Groups: groups})
	if err != nil {
		return nil, err
	}

	prefix := g.prefix
	if prefix == nil {
		prefix = fallbackPrefix
	}

	return &irc.Message{
		Prefix:  prefix,
		Command: "SPGROUPS",
		Params:  []string{channel, string(data)},
	}, nil
}
