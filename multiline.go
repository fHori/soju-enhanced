package soju

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/database"
	"codeberg.org/emersion/soju/xirc"
)

const (
	multilineCap       = "draft/multiline"
	multilineConcatTag = "draft/multiline-concat"

	minUpstreamMultilineMaxBytes = 64 * 1024
	minUpstreamMultilineMaxLines = 1024
)

type downstreamBatch struct {
	ref        string
	typ        string
	target     string
	tags       irc.Tags
	label      string
	command    string
	lines      []xirc.MultilineLine
	totalBytes int
	failed     bool
}

func resolvePassthroughCapValue(uc *upstreamConn, capName string) (string, bool) {
	if capName == multilineCap {
		if _, ok := uc.multilineLimits(); !ok {
			return "", false
		}
		return uc.caps.Available[capName], true
	}
	return extCapValue(capName, uc.caps.Available[capName])
}

func (uc *upstreamConn) multilineLimits() (xirc.MultilineLimits, bool) {
	if !uc.caps.IsEnabled(multilineCap) || !uc.caps.IsEnabled("batch") || !uc.caps.IsEnabled("message-tags") {
		return xirc.MultilineLimits{}, false
	}
	return xirc.ParseMultilineLimits(uc.caps.Available[multilineCap])
}

func (dc *downstreamConn) supportsMultiline() bool {
	return dc.caps.IsEnabled(multilineCap) && dc.caps.IsEnabled("batch")
}

func encodeMultilineMessage(command string, prefix *irc.Prefix, target string, tags irc.Tags, lines []xirc.MultilineLine) (*irc.Message, error) {
	encoded, err := xirc.EncodeMultilineLines(lines)
	if err != nil {
		return nil, err
	}

	msgTags := tags.Copy()
	delete(msgTags, "batch")
	delete(msgTags, "label")
	delete(msgTags, multilineConcatTag)
	msgTags[xirc.MultilineInternalTag] = encoded

	combined := xirc.SanitizeSingleLine(xirc.CombineMultilineLines(lines))
	return &irc.Message{
		Tags:    msgTags,
		Prefix:  prefix.Copy(),
		Command: command,
		Params:  []string{target, combined},
	}, nil
}

func hasNonBlankMultilineLine(lines []xirc.MultilineLine) bool {
	for _, line := range lines {
		if line.Text != "" {
			return true
		}
	}
	return false
}

func (uc *upstreamConn) sendMultilineBatchBody(ctx context.Context, ref, command, target string, lines []xirc.MultilineLine) {
	for i, line := range lines {
		tags := irc.Tags{"batch": ref}
		if i > 0 && line.Concat {
			tags[multilineConcatTag] = ""
		}
		uc.SendMessage(ctx, &irc.Message{
			Tags:    tags,
			Command: command,
			Params:  []string{target, line.Text},
		})
	}
	uc.SendMessage(ctx, &irc.Message{
		Command: "BATCH",
		Params:  []string{"-" + ref},
	})
}

func (uc *upstreamConn) upstreamMultilineBufferLimits() (maxBytes, maxLines int) {
	maxBytes = minUpstreamMultilineMaxBytes
	maxLines = minUpstreamMultilineMaxLines
	if limits, ok := uc.multilineLimits(); ok {
		if limits.MaxBytes > minUpstreamMultilineMaxBytes/2 && limits.MaxBytes <= math.MaxInt/2 {
			maxBytes = limits.MaxBytes * 2
		}
		if limits.MaxLines > minUpstreamMultilineMaxLines/2 && limits.MaxLines <= math.MaxInt/2 {
			maxLines = limits.MaxLines * 2
		}
	}
	return maxBytes, maxLines
}

func (uc *upstreamConn) handleUpstreamMultilineLine(b *upstreamBatch, msg *irc.Message) {
	if b.Invalid {
		return
	}
	if msg.Command != "PRIVMSG" && msg.Command != "NOTICE" {
		b.Invalid = true
		b.Lines = nil
		return
	}
	if len(msg.Params) < 2 {
		b.Invalid = true
		b.Lines = nil
		return
	}
	if b.Command == "" {
		b.Command = msg.Command
	} else if b.Command != msg.Command {
		b.Invalid = true
		b.Lines = nil
		return
	}
	if !uc.network.equalCasemap(msg.Params[0], b.Target) {
		b.Invalid = true
		b.Lines = nil
		return
	}

	concatVal, hasConcat := msg.Tags[multilineConcatTag]
	if hasConcat && concatVal != "" {
		b.Invalid = true
		b.Lines = nil
		return
	}

	text := msg.Params[1]
	if hasConcat && text == "" {
		b.Invalid = true
		b.Lines = nil
		return
	}

	if len(b.Lines) == 0 {
		hasConcat = false
		if b.Prefix == nil || b.Prefix.Name == "" || b.Prefix.Name == uc.serverPrefix.Name {
			if msg.Prefix != nil && msg.Prefix.Name != "" {
				b.Prefix = msg.Prefix.Copy()
			}
		}
		if b.Tags == nil {
			b.Tags = make(irc.Tags)
		}
		for _, k := range []string{"msgid", "account", "time"} {
			if b.Tags[k] == "" && msg.Tags[k] != "" {
				b.Tags[k] = msg.Tags[k]
			}
		}
	}

	maxBytes, maxLines := uc.upstreamMultilineBufferLimits()
	if len(b.Lines)+1 > maxLines {
		b.Invalid = true
		b.Lines = nil
		uc.logger.Printf("dropping oversized upstream draft/multiline batch for %q: exceeded %d lines", b.Target, maxLines)
		return
	}

	added := len(text)
	if len(b.Lines) > 0 && !hasConcat {
		added++
	}
	if b.TotalBytes+added > maxBytes {
		b.Invalid = true
		b.Lines = nil
		uc.logger.Printf("dropping oversized upstream draft/multiline batch for %q: exceeded %d bytes", b.Target, maxBytes)
		return
	}

	b.TotalBytes += added
	b.Lines = append(b.Lines, xirc.MultilineLine{
		Text:   text,
		Concat: hasConcat,
	})
}

func (uc *upstreamConn) handleUpstreamMultilineBatchEnd(ctx context.Context, b *upstreamBatch) error {
	if b.Invalid || len(b.Lines) == 0 || b.Command == "" || b.Target == "" || !hasNonBlankMultilineLine(b.Lines) {
		return nil
	}

	originID, downstreamLabel, err := uc.parseLabel(b.Label)
	if err == nil && originID != 0 && downstreamLabel != "" {
		if b.Outer != nil && b.Outer.Label != "" {
			uc.forEachDownstreamByID(originID, func(dc *downstreamConn) {
				ctx = downstreamLabelContextWith(ctx, dc.id, &downstreamLabelContext{
					label: downstreamLabel,
					batch: b.Outer.Ref,
				})
			})
		} else {
			uc.forEachDownstreamByID(originID, func(dc *downstreamConn) {
				ctx = downstreamLabelContextWith(ctx, dc.id, &downstreamLabelContext{
					label: downstreamLabel,
				})
			})
			defer func() {
				uc.forEachDownstreamByID(originID, func(dc *downstreamConn) {
					dc.FlushBatch(ctx)
				})
			}()
		}
	}

	prefix := b.Prefix
	if prefix == nil || prefix.Name == "" {
		prefix = uc.serverPrefix
	}

	rawTarget := b.Target
	cleanTarget := strings.TrimLeft(rawTarget, uc.availableStatusMsg)

	if uc.network.equalCasemap(prefix.Name, serviceNick) {
		uc.logger.Printf("skipping multiline %v from soju's service", b.Command)
		return nil
	}
	if uc.network.equalCasemap(cleanTarget, serviceNick) {
		uc.logger.Printf("skipping multiline %v to soju's service", b.Command)
		return nil
	}

	storedMsg, err := encodeMultilineMessage(b.Command, prefix, rawTarget, b.Tags, b.Lines)
	if err != nil {
		return err
	}

	if !uc.registered || uc.network.equalCasemap(prefix.Name, uc.serverPrefix.Name) || cleanTarget == "*" || strings.HasPrefix(cleanTarget, "$") {
		uc.produce(ctx, "", storedMsg, 0)
		return nil
	}

	directMessage := uc.isOurNick(cleanTarget)
	bufferName := cleanTarget
	if directMessage {
		bufferName = prefix.Name
	}
	if t, ok := b.Tags["+draft/channel-context"]; ok {
		ch := uc.channels.Get(string(t))
		if ch != nil && ch.Members.Has(prefix.Name) {
			bufferName = ch.Name
			directMessage = false
		}
	}

	self := uc.isOurNick(prefix.Name)
	ch := uc.network.channels.Get(bufferName)
	highlight := false
	detached := false
	if ch != nil && !self {
		if ch.Detached {
			uc.handleDetachedMessage(ctx, ch, storedMsg)
		}

		highlight = uc.network.isHighlight(storedMsg)
		if ch.DetachOn == database.FilterMessage || ch.DetachOn == database.FilterDefault || (ch.DetachOn == database.FilterHighlight && highlight) {
			uc.updateChannelAutoDetach(bufferName)
		}

		if ch.Detached && ch.RelayDetached == database.FilterNone {
			detached = true
		}
	}

	sendWebPush := !self && !detached && (highlight || directMessage)

	sourceCM := uc.network.casemap(prefix.Name)
	mt, err := uc.srv.db.GetMessageTarget(ctx, uc.network.ID, sourceCM)
	if err != nil {
		uc.logger.Printf("failed to get the message target for %q: %v", sourceCM, err)
	}
	if mt != nil {
		if mt.Muted || mt.Blocked {
			sendWebPush = false
		}
		if mt.Blocked {
			ctx = context.WithValue(ctx, contextSourceBlockedKey, true)
		}
	}

	if sendWebPush {
		timestamp, err := time.Parse(xirc.ServerTimeLayout, storedMsg.Tags["time"])
		if err != nil {
			timestamp = time.Now()
		}
		targetCM := uc.network.casemap(bufferName)
		pushMsg := storedMsg.Copy()
		delete(pushMsg.Tags, xirc.MultilineInternalTag)
		time.AfterFunc(5*time.Second, func() {
			r, err := uc.srv.db.GetReadReceipt(ctx, uc.network.ID, targetCM)
			if err != nil {
				uc.logger.Printf("failed to get the read receipt for %q: %v", bufferName, err)
				return
			}
			if r != nil && !r.Timestamp.Before(timestamp) {
				return
			}

			uc.network.pushTargetsMutex.Lock()
			uc.network.pushTargets.Set(bufferName, timestamp)
			uc.network.pushTargetsMutex.Unlock()

			uc.network.broadcastWebPush(pushMsg)
		})
	}

	uc.produce(ctx, bufferName, storedMsg, originID)
	return nil
}

func (dc *downstreamConn) sendBatchFail(ctx context.Context, label, code string, params ...string) {
	failParams := make([]string, 0, 2+len(params))
	failParams = append(failParams, "BATCH", code)
	failParams = append(failParams, params...)
	failMsg := &irc.Message{
		Prefix:  dc.srv.prefix(),
		Command: "FAIL",
		Params:  failParams,
	}
	if label != "" {
		failMsg.Tags = irc.Tags{"label": label}
	}
	dc.SendMessage(downstreamLabelContextWith(ctx, dc.id, nil), failMsg)
}

func (dc *downstreamConn) failActiveBatch(ctx context.Context, code string, params ...string) {
	b := dc.activeBatch
	if b == nil || b.failed {
		return
	}
	b.failed = true
	b.lines = nil
	label := b.label
	b.label = ""
	dc.sendBatchFail(ctx, label, code, params...)
}

func (dc *downstreamConn) handleBatch(ctx context.Context, msg *irc.Message) error {
	var tag string
	if err := parseMessageParams(msg, &tag); err != nil {
		return err
	}

	if strings.HasPrefix(tag, "+") {
		ref := tag[1:]

		if msg.Tags["batch"] != "" {
			if dc.activeBatch != nil {
				dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Nested batches are not allowed")
				return nil
			}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Nested batches are not allowed"},
			}}
		}

		if dc.activeBatch != nil {
			dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Another batch is already open")
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Another batch is already open"},
			}}
		}

		if !xirc.IsValidBatchRef(ref) {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "INVALID_REFTAG", ref, "Invalid batch reference tag"},
			}}
		}

		if len(msg.Params) < 2 {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Missing batch type"},
			}}
		}

		batchType := msg.Params[1]
		if batchType != multilineCap || !dc.supportsMultiline() {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "UNKNOWN_TYPE", ref, batchType, "Unknown batch type"},
			}}
		}

		if len(msg.Params) < 3 || msg.Params[2] == "" || strings.Contains(msg.Params[2], ",") {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Invalid multiline batch target"},
			}}
		}

		target := msg.Params[2]
		uc := dc.upstream()
		if uc == nil {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Upstream network does not support draft/multiline"},
			}}
		}
		if _, ok := uc.multilineLimits(); !ok {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Upstream network does not support draft/multiline"},
			}}
		}

		cleanTarget := strings.TrimLeft(target, uc.availableStatusMsg)
		if cleanTarget == "" || strings.HasPrefix(target, "$") || dc.casemap(cleanTarget) == serviceNickCM {
			dc.activeBatch = &downstreamBatch{ref: ref, failed: true}
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Invalid multiline batch target"},
			}}
		}

		var label string
		if labelCtx := downstreamLabelContextFrom(ctx, dc.id); labelCtx != nil {
			label = labelCtx.label
			labelCtx.label = ""
		}

		dc.activeBatch = &downstreamBatch{
			ref:    ref,
			typ:    batchType,
			target: target,
			tags:   copyClientTags(msg.Tags),
			label:  label,
		}
		return nil
	}

	if strings.HasPrefix(tag, "-") {
		ref := tag[1:]
		if dc.activeBatch == nil || dc.activeBatch.ref != ref {
			return ircError{&irc.Message{
				Command: "FAIL",
				Params:  []string{"BATCH", "MULTILINE_INVALID", "Unknown batch reference tag"},
			}}
		}

		b := dc.activeBatch
		dc.activeBatch = nil
		if b.failed {
			return nil
		}

		if len(b.lines) == 0 || b.command == "" || !hasNonBlankMultilineLine(b.lines) {
			dc.sendBatchFail(ctx, b.label, "MULTILINE_INVALID", "Empty multiline batch")
			return nil
		}

		uc := dc.upstream()
		if uc == nil {
			dc.sendBatchFail(ctx, b.label, "MULTILINE_INVALID", "Disconnected from upstream network")
			return nil
		}
		limits, ok := uc.multilineLimits()
		if !ok {
			dc.sendBatchFail(ctx, b.label, "MULTILINE_INVALID", "Upstream network does not support draft/multiline")
			return nil
		}
		if limits.MaxLines > 0 && len(b.lines) > limits.MaxLines {
			dc.sendBatchFail(ctx, b.label, "MULTILINE_MAX_LINES", strconv.Itoa(limits.MaxLines), "Multiline batch max-lines exceeded")
			return nil
		}
		if b.totalBytes > limits.MaxBytes {
			dc.sendBatchFail(ctx, b.label, "MULTILINE_MAX_BYTES", strconv.Itoa(limits.MaxBytes), "Multiline batch max-bytes exceeded")
			return nil
		}

		cleanTarget := strings.TrimLeft(b.target, uc.availableStatusMsg)
		if b.command == "PRIVMSG" && uc.network.casemap(cleanTarget) == "nickserv" {
			dc.handleNickServPRIVMSG(ctx, uc, xirc.CombineMultilineLines(b.lines))
		}

		uc.lastBatchRef++
		uRef := fmt.Sprintf("m%d", uc.lastBatchRef)
		openMsg := &irc.Message{
			Tags:    b.tags.Copy(),
			Command: "BATCH",
			Params:  []string{"+" + uRef, multilineCap, b.target},
		}

		if uc.caps.IsEnabled("echo-message") {
			sendCtx := ctx
			if b.label != "" {
				sendCtx = downstreamLabelContextWith(ctx, dc.id, &downstreamLabelContext{label: b.label})
			}
			uc.SendMessageLabeled(sendCtx, dc.id, openMsg)
			uc.sendMultilineBatchBody(ctx, uRef, b.command, b.target, b.lines)
		} else {
			uc.SendMessage(ctx, openMsg)
			uc.sendMultilineBatchBody(ctx, uRef, b.command, b.target, b.lines)

			echoTags := b.tags.Copy()
			echoTags["time"] = dc.user.FormatServerTime(time.Now())
			if uc.account != "" {
				echoTags["account"] = uc.account
			}
			prefix := &irc.Prefix{
				Name: uc.nick,
				User: uc.username,
				Host: uc.hostname,
			}
			storedMsg, err := encodeMultilineMessage(b.command, prefix, b.target, echoTags, b.lines)
			if err != nil {
				dc.logger.Printf("failed to encode multiline message: %v", err)
				return nil
			}
			produceCtx := context.TODO()
			if b.label != "" {
				produceCtx = downstreamLabelContextWith(produceCtx, dc.id, &downstreamLabelContext{label: b.label})
			}
			uc.produce(produceCtx, cleanTarget, storedMsg, dc.id)
			dc.FlushBatch(produceCtx)
		}

		uc.updateChannelAutoDetach(cleanTarget)
		return nil
	}

	return ircError{&irc.Message{
		Command: "FAIL",
		Params:  []string{"BATCH", "INVALID_REFTAG", tag, "Invalid batch reference tag"},
	}}
}

func (dc *downstreamConn) handleActiveBatchLine(ctx context.Context, msg *irc.Message) error {
	b := dc.activeBatch
	if msg.Tags["batch"] != b.ref {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Unexpected message during open batch")
		return nil
	}
	if b.failed {
		return nil
	}

	for k := range msg.Tags {
		if k != "batch" && k != multilineConcatTag {
			dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Disallowed tag on multiline batch line")
			return nil
		}
	}

	concatVal, hasConcat := msg.Tags[multilineConcatTag]
	if hasConcat && concatVal != "" {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Invalid draft/multiline-concat tag value")
		return nil
	}

	if msg.Command != "PRIVMSG" && msg.Command != "NOTICE" {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Only PRIVMSG and NOTICE are allowed in multiline batches")
		return nil
	}
	if b.command == "" {
		b.command = msg.Command
	} else if b.command != msg.Command {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Mixed PRIVMSG and NOTICE in multiline batch")
		return nil
	}

	if len(msg.Params) < 2 {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Missing message parameters in multiline batch")
		return nil
	}
	if msg.Params[0] != b.target {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID_TARGET", b.target, msg.Params[0], "Invalid multiline target")
		return nil
	}

	text := msg.Params[1]
	if hasConcat && text == "" {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Blank lines cannot use draft/multiline-concat")
		return nil
	}
	concat := hasConcat && len(b.lines) > 0

	uc := dc.upstream()
	if uc == nil {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Disconnected from upstream network")
		return nil
	}
	limits, ok := uc.multilineLimits()
	if !ok {
		dc.failActiveBatch(ctx, "MULTILINE_INVALID", "Upstream network does not support draft/multiline")
		return nil
	}

	if limits.MaxLines > 0 && len(b.lines)+1 > limits.MaxLines {
		dc.failActiveBatch(ctx, "MULTILINE_MAX_LINES", strconv.Itoa(limits.MaxLines), "Multiline batch max-lines exceeded")
		return nil
	}

	added := len(text)
	if len(b.lines) > 0 && !concat {
		added++
	}
	if b.totalBytes+added > limits.MaxBytes {
		dc.failActiveBatch(ctx, "MULTILINE_MAX_BYTES", strconv.Itoa(limits.MaxBytes), "Multiline batch max-bytes exceeded")
		return nil
	}

	b.totalBytes += added
	b.lines = append(b.lines, xirc.MultilineLine{
		Text:   text,
		Concat: concat,
	})
	return nil
}

func (dc *downstreamConn) deliverMessage(ctx context.Context, msg *irc.Message, outerBatchRef string) {
	lines, isMultiline := xirc.DecodeMultilineLines(msg.Tags[xirc.MultilineInternalTag])
	if !isMultiline {
		if outerBatchRef != "" {
			msg = msg.Copy()
			if msg.Tags == nil {
				msg.Tags = make(irc.Tags)
			}
			msg.Tags["batch"] = outerBatchRef
		}
		dc.SendMessage(ctx, msg)
		return
	}

	if len(msg.Params) < 1 {
		return
	}
	target := msg.Params[0]

	if dc.supportsMultiline() {
		openTags := msg.Tags.Copy()
		delete(openTags, xirc.MultilineInternalTag)
		delete(openTags, multilineConcatTag)

		effectiveOuter := outerBatchRef
		if effectiveOuter == "" {
			if labelCtx := downstreamLabelContextFrom(ctx, dc.id); labelCtx != nil {
				if labelCtx.batch != "" {
					effectiveOuter = labelCtx.batch
				} else if labelCtx.label != "" {
					openTags["label"] = labelCtx.label
					labelCtx.label = ""
				}
			}
		}
		if effectiveOuter != "" {
			openTags["batch"] = effectiveOuter
		}

		var innerRef string
		for {
			dc.lastBatchRef++
			innerRef = fmt.Sprintf("%v", dc.lastBatchRef)
			if innerRef != effectiveOuter {
				break
			}
		}

		dc.SendMessage(ctx, &irc.Message{
			Tags:    openTags,
			Prefix:  msg.Prefix,
			Command: "BATCH",
			Params:  []string{"+" + innerRef, multilineCap, target},
		})

		for i, line := range lines {
			lineTags := irc.Tags{"batch": innerRef}
			if i > 0 && line.Concat {
				lineTags[multilineConcatTag] = ""
			}
			dc.SendMessage(ctx, &irc.Message{
				Tags:    lineTags,
				Prefix:  msg.Prefix,
				Command: msg.Command,
				Params:  []string{target, line.Text},
			})
		}

		var closeTags irc.Tags
		if effectiveOuter != "" {
			closeTags = irc.Tags{"batch": effectiveOuter}
		}
		closePrefix := msg.Prefix
		if closePrefix == nil {
			closePrefix = dc.srv.prefix()
		}
		dc.SendMessage(ctx, &irc.Message{
			Tags:    closeTags,
			Prefix:  closePrefix,
			Command: "BATCH",
			Params:  []string{"-" + innerRef},
		})
		return
	}

	first := true
	for _, line := range lines {
		if line.Text == "" {
			continue
		}
		lineTags := msg.Tags.Copy()
		delete(lineTags, xirc.MultilineInternalTag)
		delete(lineTags, multilineConcatTag)
		if !first {
			delete(lineTags, "msgid")
		}
		if outerBatchRef != "" {
			lineTags["batch"] = outerBatchRef
		}
		dc.SendMessage(ctx, &irc.Message{
			Tags:    lineTags,
			Prefix:  msg.Prefix,
			Command: msg.Command,
			Params:  []string{target, line.Text},
		})
		first = false
	}
}
