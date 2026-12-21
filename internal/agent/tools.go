package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// The restore stick's tools: the agent reports their state with its polls
// and hands requests of the management tools to them (Agent.Tools and
// Agent.HandleMessage, set by the stick).

// toolsEvery: the state is sent when it changed, and at least this often.
const toolsEvery = time.Minute

type toolsState struct {
	last    []byte
	sentAt  time.Time
	replies []api.AgentReply
	busy    map[int64]bool
}

// toolsForPoll returns the tools' state if it should go with this poll.
func (a *Agent) toolsForPoll() json.RawMessage {
	if a.Tools == nil {
		return nil
	}
	st := a.Tools()
	if len(st) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if bytes.Equal(st, a.tools.last) && time.Since(a.tools.sentAt) < toolsEvery {
		return nil
	}
	return st
}

func (a *Agent) toolsSent(st json.RawMessage) {
	if len(st) == 0 {
		return
	}
	a.mu.Lock()
	a.tools.last, a.tools.sentAt = st, time.Now()
	a.mu.Unlock()
}

// takeReplies returns the answers to send; putBack keeps them when the
// poll failed.
func (a *Agent) takeReplies() []api.AgentReply {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.tools.replies
	a.tools.replies = nil
	return r
}

func (a *Agent) putBackReplies(r []api.AgentReply) {
	if len(r) == 0 {
		return
	}
	a.mu.Lock()
	a.tools.replies = append(r, a.tools.replies...)
	a.mu.Unlock()
}

// handleMessages answers each request in the background and polls again
// as soon as an answer is ready.
func (a *Agent) handleMessages(ctx context.Context, msgs []api.AgentMessage) {
	for _, m := range msgs {
		a.mu.Lock()
		if a.tools.busy == nil {
			a.tools.busy = map[int64]bool{}
		}
		dup := a.tools.busy[m.ID]
		a.tools.busy[m.ID] = true
		a.mu.Unlock()
		if dup {
			continue
		}
		go func(m api.AgentMessage) {
			var body json.RawMessage
			if a.HandleMessage != nil {
				body = a.HandleMessage(ctx, m.Body)
			}
			if len(body) == 0 || !json.Valid(body) {
				body = json.RawMessage(`{"error":"Dieses Gerät nimmt keine Werkzeug-Aufträge an"}`)
			}
			a.mu.Lock()
			a.tools.replies = append(a.tools.replies, api.AgentReply{ID: m.ID, Body: body})
			delete(a.tools.busy, m.ID)
			a.mu.Unlock()
			// the state changed with most requests: send it with the answer
			a.mu.Lock()
			a.tools.sentAt = time.Time{}
			a.tools.last = nil
			a.mu.Unlock()
			a.pollSoon()
		}(m)
	}
}
