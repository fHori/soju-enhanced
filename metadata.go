package soju

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/xirc"
)

const (
	metadataCap         = "draft/metadata-2"
	metadataLocalPrefix = "soju.im/"

	metadataSyncMinDelay    = time.Second
	metadataSyncMaxDelay    = 2 * time.Minute
	metadataSyncMaxAttempts = 5
)

// upstreamMetadataKeys is the list of metadata keys soju subscribes to on
// upstream servers, caches and relays to downstream connections. The most
// wanted keys come first, because servers may limit subscriptions.
var upstreamMetadataKeys = []string{
	"avatar",
	"display-name",
	"pronouns",
	"status",
	"bot",
	"homepage",
	"color",
}

// metadataUpdate is a change to a target's metadata. A nil value means that
// the key has been removed.
type metadataUpdate struct {
	target, key string
	value       *string
}

func (up *metadataUpdate) message(batchRef string) *irc.Message {
	msg := &irc.Message{
		Command: "METADATA",
		Params:  []string{up.target, up.key, "*"},
	}
	if up.value != nil {
		msg.Params = append(msg.Params, *up.value)
	}
	if batchRef != "" {
		msg.Tags = irc.Tags{"batch": batchRef}
	}
	return msg
}

type eventMetadataSync struct {
	uc     *upstreamConn
	target string
}

func (uc *upstreamConn) metadataEnabled() bool {
	return uc.registered && uc.caps.IsEnabled(metadataCap)
}

// downstreamMetadataCapValue returns the value of the metadata capability
// advertised to downstream connections. max-subs is left out: it limits the
// subscriptions soju itself has with the server.
func downstreamMetadataCapValue(uc *upstreamConn) string {
	if uc == nil || !uc.caps.IsEnabled(metadataCap) {
		return permanentDownstreamCaps[metadataCap]
	}
	tokens := []string{"before-connect"}
	for _, token := range strings.Split(uc.caps.Available[metadataCap], ",") {
		name, _, _ := strings.Cut(token, "=")
		if name == "max-keys" || name == "max-value-bytes" {
			tokens = append(tokens, token)
		}
	}
	return strings.Join(tokens, ",")
}

// subscribeMetadata must be called once registered with metadata enabled.
func (uc *upstreamConn) subscribeMetadata(ctx context.Context) {
	keys := upstreamMetadataKeys
	for _, token := range strings.Split(uc.caps.Available[metadataCap], ",") {
		if s, ok := strings.CutPrefix(token, "max-subs="); ok {
			if n, err := strconv.Atoi(s); err == nil && n >= 0 && n < len(keys) {
				keys = keys[:n]
			}
		}
	}
	if len(keys) == 0 {
		return
	}
	uc.SendMessage(ctx, &irc.Message{
		Command: "METADATA",
		Params:  append([]string{"*", "SUB"}, keys...),
	})
	// Some servers leave our own keys out of what they send for SUB
	uc.SendMessage(ctx, &irc.Message{
		Command: "METADATA",
		Params:  []string{"*", "LIST"},
	})
}

// handleMetadataSubs handles RPL_METADATASUBOK, RPL_METADATAUNSUBOK and
// RPL_METADATASUBS.
func (uc *upstreamConn) handleMetadataSubs(msg *irc.Message) {
	if len(msg.Params) < 2 {
		return
	}
	for _, param := range msg.Params[1:] {
		// Some servers send all keys in a single parameter
		for _, k := range strings.Fields(param) {
			if msg.Command == xirc.RPL_METADATAUNSUBOK {
				delete(uc.metadataSubs, strings.ToLower(k))
			} else {
				uc.metadataSubs[strings.ToLower(k)] = true
			}
		}
	}
}

// clearMetadata tells clients that everything cached is gone. It must be called
// when the connection is lost: changes are missed from then on, and the server
// sends everything again once reconnected.
func (uc *upstreamConn) clearMetadata(ctx context.Context) {
	var updates []metadataUpdate
	uc.metadata.ForEach(func(target string, m map[string]string) {
		for k := range m {
			updates = append(updates, metadataUpdate{target: target, key: k})
		}
	})
	uc.metadata = xirc.NewCaseMappingMap[map[string]string](uc.network.casemap)
	uc.forEachDownstream(func(dc *downstreamConn) {
		dc.sendMetadataUpdates(ctx, updates)
	})
}

// knowsMetadata returns whether the cache is kept up-to-date for a target.
func (uc *upstreamConn) knowsMetadata(target string) bool {
	return uc.channels.Has(target) || uc.shouldCacheUserInfo(target)
}

// forgetUser drops what is cached about a user we can't see anymore.
func (uc *upstreamConn) forgetUser(nick string) {
	uc.users.Del(nick)
	uc.metadata.Del(nick)
}

func (uc *upstreamConn) renameMetadata(oldNick, newNick string) {
	m := uc.metadata.Get(oldNick)
	uc.metadata.Del(oldNick)
	// A stale entry for the new nick belonged to someone else
	uc.metadata.Del(newNick)
	if m != nil {
		uc.metadata.Set(newNick, m)
	}
}

// cacheMetadata returns whether the cached value has changed.
func (uc *upstreamConn) cacheMetadata(up *metadataUpdate) bool {
	m := uc.metadata.Get(up.target)
	prev, ok := m[up.key]
	if up.value == nil {
		if !ok {
			return false
		}
		delete(m, up.key)
		if len(m) == 0 {
			uc.metadata.Del(up.target)
		}
		return true
	}
	if ok && prev == *up.value {
		return false
	}
	if m == nil {
		m = make(map[string]string)
		uc.metadata.Set(up.target, m)
	}
	m[up.key] = *up.value
	return true
}

// handleMetadata handles METADATA, RPL_KEYVALUE and RPL_KEYNOTSET. Servers may
// use either form to notify about changes.
func (uc *upstreamConn) handleMetadata(ctx context.Context, downstreamID uint64, batch *upstreamBatch, msg *irc.Message) error {
	var up metadataUpdate
	if msg.Command == "METADATA" {
		if err := parseMessageParams(msg, &up.target, &up.key); err != nil {
			return err
		}
		if len(msg.Params) > 3 {
			up.value = &msg.Params[3]
		}
	} else {
		if err := parseMessageParams(msg, nil, &up.target, &up.key); err != nil {
			return err
		}
		if msg.Command == xirc.RPL_KEYVALUE && len(msg.Params) > 4 {
			up.value = &msg.Params[4]
		}
	}
	if up.target == "*" {
		up.target = uc.nick
	}
	up.key = strings.ToLower(up.key)

	// Notifications aren't replies, even if they carry a label: servers send the
	// metadata of a channel in response to JOIN
	if msg.Command == "METADATA" || msg.Params[0] == "*" {
		downstreamID = 0
	}

	if downstreamID != 0 {
		uc.forwardMsgByID(ctx, downstreamID, msg)
		if !uc.knowsMetadata(up.target) {
			return nil
		}
	}

	if !slices.Contains(upstreamMetadataKeys, up.key) || !uc.cacheMetadata(&up) {
		return nil
	}

	if batch != nil && downstreamID == 0 {
		// Sent as a single batch once complete
		batch.Metadata = append(batch.Metadata, up)
		return nil
	}

	uc.forEachDownstream(func(dc *downstreamConn) {
		if dc.id != downstreamID && dc.metadataSubs[up.key] {
			dc.SendMessage(ctx, up.message(""))
		}
	})
	return nil
}

func (uc *upstreamConn) handleMetadataBatchEnd(ctx context.Context, batch *upstreamBatch) {
	if batch.Type == "metadata" && len(batch.Params) > 0 {
		delete(uc.metadataSyncs, uc.network.casemap(batch.Params[0]))
	}
	uc.forEachDownstream(func(dc *downstreamConn) {
		dc.sendMetadataUpdates(ctx, batch.Metadata)
	})
}

// handleMetadataSyncLater handles RPL_METADATASYNCLATER.
func (uc *upstreamConn) handleMetadataSyncLater(msg *irc.Message) error {
	var target string
	if err := parseMessageParams(msg, nil, &target); err != nil {
		return err
	}

	targetCM := uc.network.casemap(target)
	attempt := uc.metadataSyncs[targetCM]
	if attempt >= metadataSyncMaxAttempts {
		uc.logger.Printf("giving up on synchronizing metadata for %q", target)
		return nil
	}
	uc.metadataSyncs[targetCM] = attempt + 1

	delay := 5 * time.Second << attempt
	if len(msg.Params) > 2 {
		if secs, err := strconv.ParseUint(msg.Params[2], 10, 16); err == nil {
			delay = time.Duration(secs) * time.Second
		}
	}
	delay = min(max(delay, metadataSyncMinDelay), metadataSyncMaxDelay)

	time.AfterFunc(delay, func() {
		select {
		case uc.network.user.events <- eventMetadataSync{uc: uc, target: target}:
			// ok
		default:
			uc.logger.Printf("skipping metadata synchronization: event queue is full")
		}
	})
	return nil
}

func (uc *upstreamConn) syncMetadata(ctx context.Context, target string) {
	if uc.network.conn != uc || !uc.metadataEnabled() {
		return
	}
	if uc.isChannel(target) && !uc.channels.Has(target) {
		return
	}
	uc.SendMessage(ctx, &irc.Message{
		Command: "METADATA",
		Params:  []string{target, "SYNC"},
	})
}

// sendMetadataUpdates sends the updates the client is subscribed to.
func (dc *downstreamConn) sendMetadataUpdates(ctx context.Context, updates []metadataUpdate) {
	var l []metadataUpdate
	for _, up := range updates {
		if dc.metadataSubs[up.key] {
			l = append(l, up)
		}
	}
	if len(l) == 0 || !dc.caps.IsEnabled(metadataCap) {
		return
	}
	dc.SendBatch(ctx, "metadata", nil, nil, func(batchRef string) {
		for _, up := range l {
			dc.SendMessage(ctx, up.message(batchRef))
		}
	})
}

func metadataUpdates(target string, m map[string]string) []metadataUpdate {
	var l []metadataUpdate
	for k, v := range m {
		l = append(l, metadataUpdate{target: target, key: k, value: &v})
	}
	return l
}

// sendCachedMetadata sends everything cached for the specified keys.
func (dc *downstreamConn) sendCachedMetadata(ctx context.Context, keys []string) {
	uc := dc.upstream()
	if uc == nil || len(keys) == 0 {
		return
	}
	var updates []metadataUpdate
	uc.metadata.ForEach(func(target string, m map[string]string) {
		for _, up := range metadataUpdates(target, m) {
			if slices.Contains(keys, up.key) {
				updates = append(updates, up)
			}
		}
	})
	dc.sendMetadataUpdates(ctx, updates)
}

// sendChannelMetadata sends what is cached for a channel and its members, for
// a client which didn't have the channel until now.
func (dc *downstreamConn) sendChannelMetadata(ctx context.Context, ch *upstreamChannel) {
	if len(dc.metadataSubs) == 0 || ch.conn.metadata.Len() == 0 {
		return
	}
	updates := metadataUpdates(ch.Name, ch.conn.metadata.Get(ch.Name))
	ch.Members.ForEach(func(nick string, _ *xirc.MembershipSet) {
		updates = append(updates, metadataUpdates(nick, ch.conn.metadata.Get(nick))...)
	})
	dc.sendMetadataUpdates(ctx, updates)
}

// forwardMetadataCommand forwards a METADATA command to the upstream server if
// soju can't answer it on its own. It returns false if soju has to handle it.
func (dc *downstreamConn) forwardMetadataCommand(ctx context.Context, target, subcommand string, msg *irc.Message) bool {
	uc := dc.upstream()
	if uc == nil || !uc.metadataEnabled() {
		return false
	}

	switch subcommand {
	case "GET":
		// Replies can't be told apart from notifications without labels
		if !uc.caps.IsEnabled("labeled-response") || len(msg.Params) < 3 {
			return false
		}
		// Servers may not send the metadata of users who are only monitored
		known := target == "*" || uc.isOurNick(target) || uc.channels.Has(target) || uc.sharesChannel(target)
		cached := true
		for _, k := range msg.Params[2:] {
			k = strings.ToLower(k)
			if strings.HasPrefix(k, metadataLocalPrefix) {
				return false
			}
			cached = cached && uc.metadataSubs[k]
		}
		if known && cached {
			return false
		}
	case "SET":
		if len(msg.Params) < 3 || strings.HasPrefix(strings.ToLower(msg.Params[2]), metadataLocalPrefix) {
			return false
		}
	case "CLEAR":
		// For other targets, this clears soju's own keys
		if target != "*" && !uc.isOurNick(target) {
			return false
		}
	default:
		return false
	}

	uc.SendMessageLabeled(ctx, dc.id, &irc.Message{
		Command: "METADATA",
		Params:  msg.Params,
	})
	return true
}

// cachedMetadata returns what upstream servers have for a target. The second
// return value indicates whether the upstream server supports metadata.
func (dc *downstreamConn) cachedMetadata(target string) (map[string]string, bool) {
	uc := dc.upstream()
	if uc == nil || !uc.metadataEnabled() {
		return nil, false
	}
	if target == "*" {
		target = uc.nick
	}
	return uc.metadata.Get(target), true
}
