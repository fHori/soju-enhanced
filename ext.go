package soju

import (
	"context"
	"fmt"
	"strings"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/ext"
	_ "codeberg.org/emersion/soju/ext/seedpool"
	"codeberg.org/emersion/soju/xirc"
)

var extCapOwners = make(map[string]ext.Extension)

func init() {
	for _, e := range ext.All() {
		registerExtensionCaps(e)
	}
}

func registerExtensionCaps(e ext.Extension) {
	for _, capName := range e.Caps() {
		capName = strings.ToLower(capName)
		if _, core := permanentDownstreamCaps[capName]; core {
			panic(fmt.Sprintf("ext: extension %q cannot override core cap %q", e.Name(), capName))
		}
		permanentUpstreamCaps[capName] = true
		passthroughDownstreamCaps[capName] = ""
		extCapOwners[capName] = e
	}
}

func extCapValue(capName, upstreamValue string) (string, bool) {
	if e, ok := extCapOwners[capName]; ok {
		if h, ok := e.(ext.CapValueHandler); ok {
			return h.CapValue(capName, upstreamValue)
		}
	}
	return upstreamValue, true
}

type downstreamAdapter struct {
	dc *downstreamConn
}

func (a downstreamAdapter) HasCap(name string) bool {
	return a.dc.caps.IsEnabled(name)
}

func (a downstreamAdapter) SendMessage(ctx context.Context, msg *irc.Message) {
	a.dc.SendMessage(ctx, msg)
}

func (a downstreamAdapter) Logf(format string, v ...any) {
	a.dc.logger.Printf(format, v...)
}

type channelAdapter struct {
	ch *upstreamChannel
}

func (a channelAdapter) Name() string {
	return a.ch.Name
}

func (a channelAdapter) ServerPrefix() *irc.Prefix {
	return a.ch.conn.serverPrefix
}

func (a channelAdapter) CaseMapping() xirc.CaseMapping {
	return a.ch.conn.network.casemap
}

func (a channelAdapter) GetState(key string) any {
	if a.ch.ext == nil {
		return nil
	}
	return a.ch.ext[key]
}

func (a channelAdapter) SetState(key string, val any) {
	if a.ch.ext == nil {
		a.ch.ext = make(map[string]any)
	}
	a.ch.ext[key] = val
}

type upstreamAdapter struct {
	uc *upstreamConn
}

func (a upstreamAdapter) Channel(name string) ext.Channel {
	ch := a.uc.channels.Get(name)
	if ch == nil {
		return nil
	}
	return channelAdapter{ch}
}

func (a upstreamAdapter) IsChannelDetached(name string) bool {
	c := a.uc.network.channels.Get(name)
	return c != nil && c.Detached
}

func (a upstreamAdapter) CaseMapping() xirc.CaseMapping {
	return a.uc.network.casemap
}

func (a upstreamAdapter) ServerPrefix() *irc.Prefix {
	return a.uc.serverPrefix
}

func (a upstreamAdapter) CapValue(name string) (string, bool) {
	name = strings.ToLower(name)
	if !a.uc.caps.IsEnabled(name) {
		return "", false
	}
	return a.uc.caps.Available[name], true
}

func (a upstreamAdapter) ForEachDownstream(f func(dc ext.Downstream)) {
	a.uc.forEachDownstream(func(dc *downstreamConn) {
		f(downstreamAdapter{dc})
	})
}

func (a upstreamAdapter) ForEachDownstreamByID(id uint64, f func(dc ext.Downstream)) {
	a.uc.forEachDownstreamByID(id, func(dc *downstreamConn) {
		f(downstreamAdapter{dc})
	})
}

func (a upstreamAdapter) SendMessage(ctx context.Context, msg *irc.Message) {
	a.uc.SendMessage(ctx, msg)
}

func (a upstreamAdapter) Logf(format string, v ...any) {
	a.uc.logger.Printf(format, v...)
}

func extHandleUpstream(ctx context.Context, uc *upstreamConn, downstreamID uint64, msg *irc.Message) (bool, error) {
	u := upstreamAdapter{uc}
	for _, e := range ext.All() {
		h, ok := e.(ext.UpstreamHandler)
		if !ok {
			continue
		}
		handled, err := h.HandleUpstream(ctx, u, downstreamID, msg)
		if err != nil || handled {
			return handled, err
		}
	}
	return false, nil
}

func extHandleDownstream(ctx context.Context, dc *downstreamConn, msg *irc.Message) (bool, error) {
	d := downstreamAdapter{dc}
	var u ext.Upstream
	if uc := dc.upstream(); uc != nil {
		u = upstreamAdapter{uc}
	}
	for _, e := range ext.All() {
		h, ok := e.(ext.DownstreamHandler)
		if !ok {
			continue
		}
		handled, err := h.HandleDownstream(ctx, d, u, msg)
		if err != nil || handled {
			return handled, err
		}
	}
	return false, nil
}

func extOnSendNames(ctx context.Context, dc *downstreamConn, ch *upstreamChannel) {
	d := downstreamAdapter{dc}
	c := channelAdapter{ch}
	for _, e := range ext.All() {
		if h, ok := e.(ext.ChannelNamesHandler); ok {
			h.OnSendNames(ctx, d, c)
		}
	}
}

func extOnNick(ch *upstreamChannel, oldNick, newNick string) {
	c := channelAdapter{ch}
	for _, e := range ext.All() {
		if h, ok := e.(ext.ChannelMemberHandler); ok {
			h.OnNick(c, oldNick, newNick)
		}
	}
}

func extOnRemoveMember(ch *upstreamChannel, nick string) {
	c := channelAdapter{ch}
	for _, e := range ext.All() {
		if h, ok := e.(ext.ChannelMemberHandler); ok {
			h.OnRemoveMember(c, nick)
		}
	}
}

func extOnCaseMapping(ch *upstreamChannel, cm xirc.CaseMapping) {
	c := channelAdapter{ch}
	for _, e := range ext.All() {
		if h, ok := e.(ext.ChannelMemberHandler); ok {
			h.OnCaseMapping(c, cm)
		}
	}
}
