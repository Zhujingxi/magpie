package gateway

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/testenv"
	"github.com/yetone/magpie/internal/usage"
)

func TestTrafficDatabaseRecordsOwner(t *testing.T) {
	fresh(t)
	serveOn(t, "fake", "k", []string{"m1"}, archiveVendor{})
	keys, secrets := newCaller(t, "owner", "other")
	dir := testenv.TempDir(t)
	t.Setenv("MAGPIE_ADDR", "127.0.0.1:0")
	t.Setenv("MAGPIE_TRAFFIC_DIR", dir)
	t.Setenv("MAGPIE_TRAFFIC_KEY_IDS", keys[0].ID)
	s := New()
	cancel, done, err := listeningOrRefused(t, s)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	s.lnMu.Lock()
	addr := s.ln.Addr().String()
	s.lnMu.Unlock()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	for i, secret := range secrets {
		text := []string{"my question", "other question"}[i]
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"fake/m1","messages":[{"role":"user","content":"`+text+`"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		reply, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(reply), "done") {
			t.Fatalf("relay failed: %d", res.StatusCode)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "traffic.sqlite")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal("missing persistent traffic database after gateway shutdown:", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatal("public database")
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count, in, out int
	var caller, prompt, reply string
	err = db.QueryRow(`SELECT count(*),caller,input_tokens,output_tokens,
 (SELECT text FROM transcript WHERE side='input'),
 (SELECT text FROM transcript WHERE side='output') FROM requests`).Scan(&count, &caller, &in, &out, &prompt, &reply)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || caller != "owner" || in != 3 || out != 1 || prompt != "my question" || reply != "done" {
		t.Errorf("unexpected transcript: %d %s %d %d %q %q", count, caller, in, out, prompt, reply)
	}
}

func startTestTraffic(t *testing.T, s *Server, id string) *trafficDB {
	t.Helper()
	store, err := openTraffic(testenv.TempDir(t), id)
	if err != nil {
		t.Fatal(err)
	}
	s.recorder.Store(store)
	t.Cleanup(store.close)
	return store
}

func reopenTraffic(t *testing.T, store *trafficDB) *sql.DB {
	t.Helper()
	store.close()
	db, err := sql.Open("sqlite", filepath.Join(store.dir, "traffic.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func trafficCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: got %d, want %d", query, got, want)
	}
}

func TestTrafficDatabaseWebSocket(t *testing.T) {
	fresh(t)
	sockUp(t, &respUp{})
	keys, secrets := newCaller(t, "Laptop")
	s, ts := sockServer(t)
	store := startTestTraffic(t, s, keys[0].ID)
	h := http.Header{"X-Test-Remote": {"192.168.1.9:5000"}, "Authorization": {"Bearer " + secrets[0]}, SessionHeader: {"thread"}}
	c, _, err := dialSock(t, ts, "/v1/responses", h)
	if err != nil {
		t.Fatal(err)
	}
	got := c.turn(create("", userHi))
	got = c.turn(create(last(got).Get("response.id").String(), userMore))
	if last(got).Get("type").String() != "response.completed" {
		t.Fatal("second turn failed")
	}
	c.c.CloseNow()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s.sockets.drain(ctx)
	db := reopenTraffic(t, store)
	trafficCount(t, db, `SELECT count(*) FROM requests WHERE input_tokens=300 AND output_tokens=50 AND partial=0 AND session='thread'`, 2)
	trafficCount(t, db, `SELECT count(*) FROM transcript WHERE side='output' AND text LIKE 'answer %'`, 2)
}

func TestTrafficDatabaseDirectCodex(t *testing.T) {
	fresh(t)
	chatgpt(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(`data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"direct answer"}]}],"usage":{"input_tokens":9,"output_tokens":2}}}`))
	})
	s := New()
	store := startTestTraffic(t, s, "owner")
	r := httptest.NewRequest("POST", CodexPath+"/responses", strings.NewReader(`{"model":"gpt-5.5","stream":true,"input":"direct question"}`))
	r.Header.Set("Authorization", "Bearer chatgpt-token")
	r.Header.Set("User-Agent", "codex/1")
	r = r.WithContext(access.WithIdentity(r.Context(), access.Identity{KeyID: "owner", KeyName: "Laptop"}))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("direct Codex HTTP %d", w.Code)
	}
	db := reopenTraffic(t, store)
	trafficCount(t, db, `SELECT count(*) FROM requests WHERE input_tokens=9 AND output_tokens=2`, 1)
	trafficCount(t, db, `SELECT count(*) FROM transcript WHERE text='direct answer'`, 1)
}

func TestTrafficDatabaseFallback(t *testing.T) {
	plan := &fake{ctype: "application/json", code: 429, reply: `{"error":{"message":"busy"}}`}
	spare := &fake{ctype: "application/json", reply: `{"id":"ok","choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`}
	twoProviders(t, plan, spare)
	s := New()
	store := startTestTraffic(t, s, "owner")
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(chatReq))
	r = r.WithContext(access.WithIdentity(r.Context(), access.Identity{KeyID: "owner", KeyName: "Laptop"}))
	s.Handler().ServeHTTP(httptest.NewRecorder(), r)
	db := reopenTraffic(t, store)
	trafficCount(t, db, `SELECT count(*) FROM requests WHERE status=200 AND provider='spare' AND total_tokens=15`, 1)
	trafficCount(t, db, `SELECT count(*) FROM transcript WHERE side='output' AND text='done'`, 1)
}

func TestTrafficDatabaseHistory(t *testing.T) {
	dir := testenv.TempDir(t)
	if _, err := openTraffic(dir, ", "); err == nil {
		t.Fatal("recording without selected keys")
	}
	store, err := openTraffic(dir, "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	trafficCount(t, store.db, "SELECT max_page_count*page_size/1048576 FROM pragma_max_page_count, pragma_page_size", 64<<10)
	input := `{"model":"m1","messages":[{"role":"user","content":"` + strings.Repeat("A", 300<<10) + ` final question ` + archiveKey + `"},{"role":"assistant","content":[{"type":"tool_use","name":"read","id":"call1","input":{"path":"file"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":"data"}]}]}`
	turn := trafficTurn{at: time.Now(), proto: provider.Anthropic, caller: "Laptop", agent: "test", session: "thread", status: 200,
		input: []byte(input), output: []byte(`{"content":[{"type":"text","text":"complete answer"}]}`),
		rows: []usage.Record{{HandedOn: true, Status: 429, Input: 2}, {Status: 200, Input: 3, Output: 10, Reasoning: 4, CacheRead: 30, CacheWrite: 5}}}
	for range 2 {
		if err := store.writeTurn(turn); err != nil {
			t.Fatal(err)
		}
	}
	trafficCount(t, store.db, `SELECT count(*) FROM requests WHERE total_tokens=50 AND input_tokens=40 AND reasoning_tokens=4 AND partial=0`, 2)
	trafficCount(t, store.db, `SELECT count(*) FROM usage_rows WHERE handed_on`, 2)
	trafficCount(t, store.db, `SELECT count(*) FROM messages WHERE text LIKE '%final question%'`, 1)
	trafficCount(t, store.db, `SELECT count(*) FROM transcript WHERE tool_id='call1'`, 4)
	var leaked int
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE instr(text,?)>0", archiveKey).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatal("prompt secret persisted", err)
	}
	if _, err := store.db.Exec("DELETE FROM requests WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	trafficCount(t, store.db, "SELECT count(*) FROM transcript WHERE text='complete answer'", 1)
	if err := store.makeRoom(1); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"parts", "messages", "usage_rows", "requests"} {
		trafficCount(t, store.db, "SELECT count(*) FROM "+table, 0)
	}
}

func TestTrafficDatabaseConcurrentCancellation(t *testing.T) {
	s := New()
	store := startTestTraffic(t, s, "owner")
	var group sync.WaitGroup
	for i := range 12 {
		group.Go(func() {
			ctx, cancel := context.WithCancel(access.WithIdentity(t.Context(), access.Identity{KeyID: "owner", KeyName: "Laptop"}))
			r := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", nil)
			r.Header.Set(SessionHeader, "overlap")
			w, r, finish := s.trackTraffic(httptest.NewRecorder(), r, provider.Chat, []byte(chatReq))
			defer finish()
			defer cancel()
			trafficUsage(r.Context(), usage.Record{Input: i, Status: 499})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"part %d\"}}]}\n\n", i)
		})
	}
	group.Wait()
	db := reopenTraffic(t, store)
	trafficCount(t, db, `SELECT count(*) FROM requests r JOIN transcript t ON t.request_id=r.id
 WHERE r.partial AND r.status=499 AND t.side='output' AND t.text='part '||r.input_tokens`, 12)
}
