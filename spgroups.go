package soju

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/xirc"
)

const seedpoolEnhancedCap = "seedpool/enhanced"

type spGroupJSON struct {
	Name     string   `json:"name"`
	Position int      `json:"position"`
	Users    []string `json:"users"`
}

type spGroupsPayload struct {
	Groups []spGroupJSON `json:"groups"`
}

type spChannelGroups struct {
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

func newSPChannelGroups(prefix *irc.Prefix, cm xirc.CaseMapping) *spChannelGroups {
	return &spChannelGroups{
		prefix:    cloneServicePrefix(prefix),
		positions: make(map[string]int),
		members:   xirc.NewCaseMappingMap[string](cm),
		casemap:   cm,
	}
}

func parseSPGroups(prefix *irc.Prefix, payload string, cm xirc.CaseMapping) (*spChannelGroups, error) {
	var parsed spGroupsPayload
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		return nil, err
	}
	if parsed.Groups == nil {
		return nil, fmt.Errorf("missing groups field in SPGROUPS payload")
	}

	g := newSPChannelGroups(prefix, cm)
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

func (g *spChannelGroups) setMember(prefix *irc.Prefix, nick, group string) {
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

func (g *spChannelGroups) removeNick(nick string) {
	if g == nil {
		return
	}
	g.members.Del(nick)
}

func (g *spChannelGroups) renameNick(oldNick, newNick string) {
	if g == nil {
		return
	}
	if group := g.members.Get(oldNick); group != "" {
		g.members.Del(oldNick)
		g.members.Set(newNick, group)
	}
}

func (g *spChannelGroups) setCaseMapping(cm xirc.CaseMapping) {
	if g == nil {
		return
	}
	g.casemap = cm
	g.members.SetCaseMapping(cm)
}

func (g *spChannelGroups) toMessage(channel string, fallbackPrefix *irc.Prefix) (*irc.Message, error) {
	byGroup := make(map[string][]string)
	g.members.ForEach(func(nick, group string) {
		byGroup[group] = append(byGroup[group], nick)
	})

	groups := make([]spGroupJSON, 0, len(byGroup))
	for name, users := range byGroup {
		sort.Strings(users)
		groups = append(groups, spGroupJSON{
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

	data, err := json.Marshal(spGroupsPayload{Groups: groups})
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

func sendSPGroups(ctx context.Context, dc *downstreamConn, ch *upstreamChannel) {
	if !dc.caps.IsEnabled(seedpoolEnhancedCap) || ch.spGroups == nil {
		return
	}
	msg, err := ch.spGroups.toMessage(ch.Name, ch.conn.serverPrefix)
	if err != nil {
		dc.logger.Printf("failed to build SPGROUPS for %q: %v", ch.Name, err)
		return
	}
	dc.SendMessage(ctx, msg)
}
