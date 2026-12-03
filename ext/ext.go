package ext

import (
	"context"
	"fmt"
	"sync"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/xirc"
)

// Downstream represents a connected client session.
type Downstream interface {
	HasCap(name string) bool
	SendMessage(ctx context.Context, msg *irc.Message)
	Logf(format string, v ...any)
}

// Channel represents a joined upstream channel and per-extension state.
type Channel interface {
	Name() string
	ServerPrefix() *irc.Prefix
	CaseMapping() xirc.CaseMapping
	GetState(key string) any
	SetState(key string, val any)
}

// Upstream represents a network's upstream IRC connection.
type Upstream interface {
	Channel(name string) Channel
	IsChannelDetached(name string) bool
	CaseMapping() xirc.CaseMapping
	ServerPrefix() *irc.Prefix
	CapValue(name string) (string, bool)
	ForEachDownstream(f func(dc Downstream))
	ForEachDownstreamByID(id uint64, f func(dc Downstream))
	SendMessage(ctx context.Context, msg *irc.Message)
	Logf(format string, v ...any)
}

// Extension defines a self-contained bouncer capability/protocol module.
type Extension interface {
	Name() string
	Caps() []string
}

// CapValueHandler optionally transforms or filters an upstream capability's
// value before advertising it to downstream clients. Returning ok=false
// withdraws the capability downstream (CAP DEL).
type CapValueHandler interface {
	CapValue(capName, upstreamValue string) (downstreamValue string, ok bool)
}

// UpstreamHandler handles custom messages received from an upstream server.
type UpstreamHandler interface {
	HandleUpstream(ctx context.Context, uc Upstream, downstreamID uint64, msg *irc.Message) (handled bool, err error)
}

// DownstreamHandler handles custom messages received from a downstream client.
type DownstreamHandler interface {
	HandleDownstream(ctx context.Context, dc Downstream, uc Upstream, msg *irc.Message) (handled bool, err error)
}

// ChannelNamesHandler emits extension state right after RPL_ENDOFNAMES.
type ChannelNamesHandler interface {
	OnSendNames(ctx context.Context, dc Downstream, ch Channel)
}

// ChannelMemberHandler keeps per-channel extension state synced with membership changes.
type ChannelMemberHandler interface {
	OnNick(ch Channel, oldNick, newNick string)
	OnRemoveMember(ch Channel, nick string)
	OnCaseMapping(ch Channel, cm xirc.CaseMapping)
}

var (
	mu       sync.RWMutex
	registry []Extension
	byName   = make(map[string]Extension)
)

// Register registers an extension (typically from an init function).
func Register(e Extension) {
	if e == nil {
		panic("ext: Register nil extension")
	}
	name := e.Name()
	if name == "" {
		panic("ext: Register extension with empty name")
	}

	mu.Lock()
	defer mu.Unlock()
	if _, exists := byName[name]; exists {
		panic(fmt.Sprintf("ext: duplicate extension %q", name))
	}
	byName[name] = e
	registry = append(registry, e)
}

// All returns a snapshot of all registered extensions in registration order.
func All() []Extension {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Extension, len(registry))
	copy(out, registry)
	return out
}

// ForwardCapMessage forwards msg to attached downstream connections that enabled capName.
func ForwardCapMessage(ctx context.Context, uc Upstream, channel, capName string, msg *irc.Message) {
	if uc.IsChannelDetached(channel) {
		return
	}
	uc.ForEachDownstream(func(dc Downstream) {
		if dc.HasCap(capName) {
			dc.SendMessage(ctx, msg)
		}
	})
}
