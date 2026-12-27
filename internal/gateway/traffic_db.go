package gateway

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/redact"
	"github.com/yetone/magpie/internal/sessions"
	"github.com/yetone/magpie/internal/usage"
)

// Capture only authenticated callers selected by stable gateway key id.
// Each HTTP request (or WebSocket turn) owns its accounting rows, even
// when two requests in one session are running at once.
type trafficDB struct {
	db      *sql.DB
	dir     string
	keys    map[string]bool
	queue   chan trafficTurn
	done    chan struct{}
	mu      sync.Mutex
	closed  bool
	pending int
}

const (
	trafficInputLimit  = 32 << 20
	trafficOutputLimit = 16 << 20
	trafficQueueBytes  = 64 << 20
)

type trafficTurn struct {
	at                                      time.Time
	proto                                   provider.Protocol
	endpoint, caller, agent, session, model string
	status                                  int
	partial                                 bool
	input, output                           []byte
	rows                                    []usage.Record
}

type trafficAccount struct {
	mu   sync.Mutex
	rows []usage.Record
}

type trafficContextKey struct{}

func (s *Server) startTraffic() func() {
	dir := appdir.Getenv("MAGPIE_TRAFFIC_DIR")
	if dir == "" {
		return func() {}
	}
	store, err := openTraffic(dir, os.Getenv("MAGPIE_TRAFFIC_KEY_IDS"))
	if err != nil {
		log.Printf("traffic database disabled: %v", err)
		return func() {}
	}
	s.recorder.Store(store)
	log.Printf("traffic database ready for %d gateway keys", len(store.keys))
	return func() {
		s.recorder.CompareAndSwap(store, nil)
		store.close()
	}
}

func openTraffic(dir, ids string) (*trafficDB, error) {
	keys := make(map[string]bool)
	for id := range strings.SplitSeq(ids, ",") {
		if id = strings.TrimSpace(id); id != "" {
			keys[id] = true
		}
	}
	if len(keys) == 0 || !filepath.IsAbs(dir) {
		return nil, errors.New("need an absolute directory and selected gateway key IDs")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("traffic directory must be private")
	}
	db, err := trafficSQLite(filepath.Join(dir, "traffic.sqlite"))
	if err != nil {
		return nil, err
	}
	store := &trafficDB{db: db, dir: dir, keys: keys, queue: make(chan trafficTurn, 64), done: make(chan struct{})}
	go store.writeLoop()
	return store, nil
}

func (store *trafficDB) close() {
	store.mu.Lock()
	if !store.closed {
		store.closed = true
		close(store.queue)
	}
	store.mu.Unlock()
	<-store.done
}

// trackTraffic wraps the agent-facing exchange once. The deferred write
// sees what reached the caller after retries, including a partial stream.
// No request or response headers are copied.
func (s *Server) trackTraffic(w http.ResponseWriter, r *http.Request, proto provider.Protocol, body []byte) (http.ResponseWriter, *http.Request, func()) {
	store := s.recorder.Load()
	if store == nil || r.Context().Value(trafficContextKey{}) != nil {
		return w, r, func() {}
	}
	who := access.Caller(r.Context())
	if who.KeyID == "" || !(store.keys[who.KeyID] || store.keys[who.IssuerID()]) {
		return w, r, func() {}
	}
	account := &trafficAccount{}
	r = r.WithContext(context.WithValue(r.Context(), trafficContextKey{}, account))
	at := time.Now()
	sink := &conversationWriter{captureResponseWriter: &captureResponseWriter{
		ResponseWriter: w, full: &spool{limit: trafficOutputLimit, pattern: "magpie-traffic-*"},
	}}
	return sink, r, func() {
		defer sink.full.discard()
		turn := trafficTurn{at: at, proto: proto, endpoint: r.URL.Path, caller: who.KeyName, agent: callerOf(r).agent,
			session: sessionOf(r.Header), model: modelOf(body), status: sink.status}
		if turn.status == 0 {
			turn.status = http.StatusOK
		}
		account.mu.Lock()
		turn.rows = account.rows
		account.rows = nil
		account.mu.Unlock()
		lean, _ := leanImages(body, false)
		if len(lean) <= trafficInputLimit {
			turn.input = lean
		} else {
			turn.partial = true
		}
		// A socket can close just after response.completed. The protocol
		// parser decides whether a stream terminated, even on cancellation.
		turn.partial = turn.partial || sink.full.cut() || sink.full.size == 0
		out, err := sink.full.read()
		if err != nil {
			turn.partial = true
		}
		turn.output = out
		store.enqueue(turn)
	}
}

// trafficUsage observes the final billing numbers before they go to the
// ledger. It never attaches conversation content to an export or log.
func trafficUsage(ctx context.Context, rec usage.Record) {
	account, _ := ctx.Value(trafficContextKey{}).(*trafficAccount)
	if account == nil || rec.IsProbe() {
		return
	}
	rec.BodyIn, rec.BodyOut = "", ""
	account.mu.Lock()
	account.rows = append(account.rows, rec)
	account.mu.Unlock()
}

func (store *trafficDB) enqueue(t trafficTurn) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return
	}
	size := cap(t.input) + cap(t.output)
	if size+store.pending > trafficQueueBytes {
		// Preserve the usage row and a visible gap under pressure.
		t.input, t.output, t.partial = nil, nil, true
		size = 0
		log.Print("traffic database: queue byte limit, keeping usage only")
	}
	select {
	case store.queue <- t:
		store.pending += size
	default:
		log.Print("traffic database: queue full, skipped request")
	}
}

func (store *trafficDB) writeLoop() {
	defer close(store.done)
	defer store.db.Close()
	for t := range store.queue {
		if err := store.writeTurn(t); err != nil {
			log.Printf("traffic database: request write failed: %v", err)
		}
		store.mu.Lock()
		store.pending -= cap(t.input) + cap(t.output)
		store.mu.Unlock()
	}
}

func (t trafficTurn) parts() sessions.GatewayTurn {
	if strings.HasSuffix(t.endpoint, AlphaSearchPath) {
		return sessions.GatewayTurn{
			Input:  []sessions.Part{{Role: "user", Kind: "web_search", Text: string(redact.ScrubJSON(t.input))}},
			Output: []sessions.Part{{Role: "tool", Kind: "tool_result", Text: string(redact.ScrubJSON(t.output))}},
		}
	}
	parts := conversationTurn(t.proto, t.input, t.output)
	if len(parts.Input) == 0 && len(t.input) > 0 {
		parts.Cut = true
		parts.Input = []sessions.Part{{Role: "user", Kind: "context", Text: string(redact.ScrubJSON(t.input))}}
	}
	if len(parts.Output) == 0 && len(t.output) > 0 {
		// An unrecognised error or protocol should still leave an answer.
		parts.Cut = true
		parts.Output = []sessions.Part{{Role: "assistant", Kind: "context", Text: string(redact.ScrubJSON(t.output))}}
	}
	return parts
}
