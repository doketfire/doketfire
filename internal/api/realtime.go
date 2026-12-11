package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/realtime"
	"github.com/doketfire/doketfire/internal/schema"
)

type realtimeSubscribeRequest struct {
	ClientID      string   `json:"client_id"`
	Subscriptions []string `json:"subscriptions"`
}

// configureRealtime installs deny-by-default event authorization. The hub is
// only mounted when a policy engine is present, so every delivery is filtered.
func (s *Server) configureRealtime() {
	s.realtime.Hub.SetAccess(
		func(p authn.Principal, operation schema.Action, collection string, record map[string]any) (bool, error) {
			snapshot := s.liveSchema.Load()
			if snapshot == nil || snapshot.policy == nil {
				return false, nil
			}
			t, ok := snapshot.schema.Table(collection)
			if !ok || !t.Realtime || record == nil {
				return false, nil
			}
			switch operation {
			case schema.ActionList:
				return snapshot.policy.Allow(schema.ActionList, t, p, record, nil)
			case schema.ActionRead:
				return snapshot.policy.CanRead(t, p, record)
			default:
				return false, nil
			}
		},
		func(p authn.Principal, collection string, record map[string]any) (map[string]any, error) {
			snapshot := s.liveSchema.Load()
			if snapshot == nil || snapshot.policy == nil {
				return nil, errors.New("realtime: policy is unavailable")
			}
			t, ok := snapshot.schema.Table(collection)
			if !ok {
				return nil, errors.New("realtime: unknown collection")
			}
			return snapshot.policy.Project(t, p, record)
		},
	)
}

// handleRealtimeStream opens an SSE connection. EventSource cannot send
// Authorization headers, so streams are public until an authenticated POST
// installs subscriptions on the returned client_id.
func (s *Server) handleRealtimeStream(w http.ResponseWriter, r *http.Request) {
	if s.realtime == nil {
		s.writeError(w, r, apperr.E("api.realtime", apperr.CodeInternal, "realtime is not configured", nil))
		return
	}
	last, provided, err := parseLastEventID(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var replay []realtime.Event
	var gapEarliest int64
	if provided {
		earliest, err := s.realtime.Store.EarliestSeq(r.Context())
		if err != nil {
			s.writeError(w, r, apperrInternal("api.realtime", "check replay window", err))
			return
		}
		if earliest > 0 && last < earliest-1 {
			gapEarliest = earliest
		}
		events, err := s.realtime.Store.ChangesAfter(r.Context(), last, s.realtime.Config().BatchLimit)
		if err != nil {
			s.writeError(w, r, apperrInternal("api.realtime", "load replay events", err))
			return
		}
		replay = events
	} else {
		last = s.realtime.Hub.Sequence()
	}
	client, err := s.realtime.Hub.Connect(last)
	if err != nil {
		s.writeError(w, r, apperrInternal("api.realtime", "connect realtime client", err))
		return
	}
	defer s.realtime.Hub.Unregister(client.ID)
	if len(replay) > 0 {
		if err := s.realtime.Hub.Replay(client.ID, replay); err != nil {
			s.writeError(w, r, apperrInternal("api.realtime", "queue replay events", err))
			return
		}
	}

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	if err := writeSSE(w, rc, "connect", 0, map[string]any{"client_id": client.ID}); err != nil {
		return
	}
	if gapEarliest > 0 {
		notice := map[string]any{
			"last_event_id":      last,
			"earliest_available": gapEarliest,
		}
		if err := writeSSE(w, rc, "gap", 0, notice); err != nil {
			return
		}
	}
	heartbeat := time.NewTicker(s.realtime.Config().Heartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case ev, ok := <-client.Events():
			if !ok {
				return
			}
			if err := writeSSE(w, rc, "change", ev.Seq, ev); err != nil {
				return
			}
		}
	}
}

func writeSSE(w io.Writer, rc *http.ResponseController, event string, id int64, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode SSE data: %w", err)
	}
	var b strings.Builder
	if id > 0 {
		fmt.Fprintf(&b, "id: %d\n", id)
	}
	fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", event, data)
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	return rc.Flush()
}

func parseLastEventID(r *http.Request) (int64, bool, error) {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	if raw == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, true, apperr.E("api.realtime", apperr.CodeValidation,
			"Last-Event-ID must be a non-negative integer", err).WithDetail("field", "Last-Event-ID")
	}
	return n, true, nil
}

func (s *Server) handleRealtimeSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.realtime == nil {
		s.writeError(w, r, apperr.E("api.realtime", apperr.CodeInternal, "realtime is not configured", nil))
		return
	}
	var req realtimeSubscribeRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	p := s.principal(r)
	for _, raw := range req.Subscriptions {
		topic, rawQuery, _ := strings.Cut(strings.TrimSpace(raw), "?")
		collection, _, _ := strings.Cut(topic, "/")
		t, ok := s.schema.Table(collection)
		if !ok || !t.Realtime {
			s.writeError(w, r, apperr.E("api.realtime", apperr.CodeValidation,
				"subscription collection is not realtime-enabled", nil).WithDetail("collection", collection))
			return
		}
		if _, err := s.policy.CompileList(t, p); err != nil {
			if errors.Is(err, policy.ErrDenied) {
				s.writeError(w, r, apperr.E("api.realtime", apperr.CodeForbidden,
					"realtime subscription is not allowed", nil).WithDetail("collection", collection))
			} else {
				s.writeError(w, r, apperrInternal("api.realtime", "compile realtime policy", err))
			}
			return
		}
		if rawQuery != "" {
			values, err := url.ParseQuery(rawQuery)
			if err != nil {
				s.writeError(w, r, apperr.E("api.realtime", apperr.CodeValidation,
					"invalid subscription query", err).WithDetail("collection", collection))
				return
			}
			if filterText := strings.TrimSpace(values.Get("filter")); filterText != "" {
				expr, err := query.ParseFilter(filterText)
				if err != nil {
					s.writeError(w, r, apperr.E("api.realtime", apperr.CodeValidation,
						"invalid subscription filter", err).WithDetail("collection", collection))
					return
				}
				if err := query.ValidateExprFields(t, expr); err != nil {
					s.writeError(w, r, apperr.E("api.realtime", apperr.CodeValidation,
						"invalid subscription filter", err).WithDetail("collection", collection))
					return
				}
			}
		}
	}

	err := s.realtime.Hub.Subscribe(req.ClientID, p, req.Subscriptions)
	switch {
	case errors.Is(err, realtime.ErrInvalidSubscription):
		s.writeError(w, r, apperr.E("api.realtime", apperr.CodeValidation, "invalid subscription", err))
	case errors.Is(err, realtime.ErrClientNotFound):
		s.writeError(w, r, apperr.E("api.realtime", apperr.CodeNotFound, "realtime client not found", err))
	case err != nil:
		s.writeError(w, r, apperrInternal("api.realtime", "subscribe realtime client", err))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
