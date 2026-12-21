package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
)

// The mailbox of the restore stick's tools: management tools leave a
// request for an agent, the agent picks it up with its next poll, hands it
// to the stick's tools and sends the answer with the poll after that.

const (
	messageMaxBody = 256 << 10
	// messageTTL: requests not picked up by then are dropped (the stick is
	// gone); the caller sees them as expired.
	messageTTL = 5 * time.Minute
)

func (s *Store) queueMessage(ctx context.Context, agentID int64, body json.RawMessage) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO agent_messages (agent_id, body) VALUES ($1, $2) RETURNING id`, agentID, body).Scan(&id)
	if err == nil {
		_, _ = s.db.Exec(ctx, `DELETE FROM agent_messages WHERE created_at < now() - interval '1 day'`)
	}
	return id, err
}

// takeMessages hands the waiting requests of an agent out (once).
func (s *Store) takeMessages(ctx context.Context, agentID int64) ([]api.AgentMessage, error) {
	rows, err := s.db.Query(ctx, `UPDATE agent_messages SET delivered_at=now()
		WHERE agent_id=$1 AND delivered_at IS NULL AND created_at > now() - $2::interval
		RETURNING id, body`, agentID, messageTTL.String())
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.AgentMessage, error) {
		var m api.AgentMessage
		err := r.Scan(&m.ID, &m.Body)
		return m, err
	})
	return out, err
}

func (s *Store) saveReplies(ctx context.Context, agentID int64, replies []api.AgentReply) {
	for i, rp := range replies {
		if i >= 32 || len(rp.Body) > messageMaxBody || !json.Valid(rp.Body) {
			continue
		}
		_, _ = s.db.Exec(ctx, `UPDATE agent_messages SET reply=$3, replied_at=now() WHERE id=$1 AND agent_id=$2 AND reply IS NULL`,
			rp.ID, agentID, rp.Body)
	}
}

type messageState struct {
	ID    int64           `json:"id"`
	State string          `json:"state"` // waiting | delivered | answered | expired
	Reply json.RawMessage `json:"reply,omitempty"`
}

func (s *Store) getMessage(ctx context.Context, agentID, id int64) (messageState, error) {
	var created time.Time
	var delivered, replied *time.Time
	var reply json.RawMessage
	err := s.db.QueryRow(ctx, `SELECT created_at, delivered_at, replied_at, reply FROM agent_messages WHERE id=$1 AND agent_id=$2`, id, agentID).
		Scan(&created, &delivered, &replied, &reply)
	if err != nil {
		return messageState{}, notFound(err)
	}
	m := messageState{ID: id, State: "waiting"}
	switch {
	case replied != nil:
		m.State, m.Reply = "answered", reply
	case delivered != nil && time.Since(*delivered) > messageTTL:
		m.State = "expired"
	case delivered != nil:
		m.State = "delivered"
	case time.Since(created) > messageTTL:
		m.State = "expired"
	}
	return m, nil
}

func (s *Server) registerAPIAgentMessages(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/agents/{id}/messages", s.api(PermRestore, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		a, err := s.store.GetAgent(r.Context(), id)
		if err != nil {
			return nil, apiErr(http.StatusNotFound, "agent not found")
		}
		if !a.Recovery {
			return nil, apiErr(http.StatusBadRequest, "only restore sticks take messages")
		}
		var req struct {
			Body json.RawMessage `json:"body"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, messageMaxBody+1024)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			return nil, apiErr(http.StatusBadRequest, "invalid JSON body: %v", err)
		}
		if len(req.Body) == 0 || req.Body[0] != '{' || len(req.Body) > messageMaxBody {
			return nil, apiErr(http.StatusBadRequest, "body must be a JSON object up to 256 KB")
		}
		mid, err := s.store.queueMessage(r.Context(), id, req.Body)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": mid}, nil
	}))
	mux.HandleFunc("GET /api/v1/agents/{id}/messages/{mid}", s.api(PermRestore, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		mid, err := pathInt(r, "mid")
		if err != nil {
			return nil, err
		}
		return s.store.getMessage(r.Context(), id, mid)
	}))
}
