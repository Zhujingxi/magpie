package gui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/appdir"
)

// The normal web key can be shared. Only the configured reverse proxy
// can assert a viewer, and it must replace X-Home-User on every request.
func historyOwner(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	user := os.Getenv("MAGPIE_TRAFFIC_USER")
	proxy, proxyErr := netip.ParseAddr(os.Getenv("MAGPIE_TRAFFIC_PROXY"))
	return err == nil && proxyErr == nil && peer.Addr().Unmap() == proxy.Unmap() &&
		user != "" && len(r.Header.Values("X-Home-User")) == 1 && r.Header.Get("X-Home-User") == user &&
		appdir.Getenv("MAGPIE_TRAFFIC_DIR") != "" && strings.TrimSpace(os.Getenv("MAGPIE_TRAFFIC_KEY_IDS")) != ""
}

type historyQuery struct {
	Action   string
	Query    string
	Scope    string
	Before   int64
	After    int64
	Request  int64
	Position int
	Offset   int
	Full     bool
	Forward  bool
	Focus    *int
}

const historyPageSize = 20
const historyWindow = 8
const historyParts = 48
const historyPreview = 2048

// Bound concurrent readers and the lifetime of each SQLite snapshot. A
// rollback-journal writer needs all readers to release their shared locks.
var historyReaders = make(chan struct{}, 2)

func serveHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !historyOwner(r) || r.Header.Get("Origin") != "https://"+r.Host || len(r.Header.Values("Origin")) != 1 {
		http.NotFound(w, r)
		return
	}
	var q historyQuery
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q) != nil ||
		len(q.Query) > 512 || q.Before < 0 || q.After < 0 || q.Position < 0 || (q.Focus != nil && *q.Focus < 0) || q.Offset < 0 || q.Offset > 64<<20 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
	defer cancel()
	result, err := readHistory(ctx, q)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		w.WriteHeader(http.StatusGone)
	case errors.Is(err, errHistoryQuery):
		w.WriteHeader(http.StatusBadRequest)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		writeJSON(w, result)
	}
}

var errHistoryQuery = errors.New("invalid history query")

func readHistory(ctx context.Context, q historyQuery) (any, error) {
	select {
	case historyReaders <- struct{}{}:
		defer func() { <-historyReaders }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	dir := appdir.Getenv("MAGPIE_TRAFFIC_DIR")
	path := filepath.Join(dir, "traffic.sqlite")
	for _, name := range []string{dir, path} {
		info, err := os.Lstat(name)
		if err != nil || info.Mode().Perm()&0077 != 0 || (name == dir && !info.IsDir()) || (name == path && !info.Mode().IsRegular()) {
			return nil, errors.New("private traffic store unavailable")
		}
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=query_only(1)&_pragma=trusted_schema(0)&_pragma=busy_timeout(300)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	switch q.Action {
	case "list":
		if q.Query != "" || q.Scope != "" {
			return searchHistory(ctx, tx, q)
		}
		return recentHistory(ctx, tx, q.Before)
	case "read":
		return readConversation(ctx, tx, q)
	case "parts":
		return readHistoryParts(ctx, tx, q.Request, q.Position, q.Full, q.Forward)
	case "text":
		var body string
		err := tx.QueryRowContext(ctx, `SELECT substr(m.text,?,32769) FROM parts p JOIN messages m ON m.id=p.message_id
		 WHERE p.request_id=? AND p.position=?`, q.Offset+1, q.Request, q.Position).Scan(&body)
		if err != nil {
			return nil, err
		}
		chunk := []rune(body)
		return map[string]any{"text": string(chunk[:min(len(chunk), 32768)]), "more": len(chunk) > 32768}, nil
	default:
		return nil, errHistoryQuery
	}
}

type historyItem struct {
	ID       int64  `json:"id"`
	Started  string `json:"started"`
	Caller   string `json:"caller"`
	Agent    string `json:"agent"`
	Model    string `json:"model"`
	Preview  string `json:"preview"`
	Role     string `json:"role,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Position int    `json:"position"`
	Hit      int    `json:"hit,omitempty"`
}

type historyList struct {
	Items  []historyItem `json:"items"`
	Before int64         `json:"before,omitempty"`
	After  int64         `json:"after,omitempty"`
}

// Pick the newest request per caller and session. Empty session IDs
// describe independent exchanges even when the same client made them.
func recentHistory(ctx context.Context, tx *sql.Tx, before int64) (historyList, error) {
	var page historyList
	started := "~"
	if before > 0 {
		if err := tx.QueryRowContext(ctx, "SELECT started FROM requests WHERE id=?", before).Scan(&started); err != nil {
			return page, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.started,r.caller,r.agent,r.model,
	 COALESCE((SELECT substr(m.text,1,180) FROM parts p JOIN messages m ON m.id=p.message_id
	   WHERE p.request_id=r.id AND m.role='user' ORDER BY p.position DESC LIMIT 1),
	  (SELECT substr(m.text,1,180) FROM parts p JOIN messages m ON m.id=p.message_id
	   WHERE p.request_id=r.id AND m.role='assistant' ORDER BY p.position DESC LIMIT 1),'')
	 FROM requests r WHERE (r.started,r.id)<(?,?) AND (r.session='' OR NOT EXISTS(
	   SELECT 1 FROM requests newer WHERE newer.session=r.session AND newer.caller=r.caller
	   AND (newer.started,newer.id)>(r.started,r.id)))
	 ORDER BY r.started DESC,r.id DESC LIMIT ?`, started, before, historyPageSize+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Items) == historyPageSize {
			page.Before = page.Items[len(page.Items)-1].ID
			break
		}
		var item historyItem
		if err := rows.Scan(&item.ID, &item.Started, &item.Caller, &item.Agent, &item.Model, &item.Preview); err != nil {
			return page, err
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

// Scan unique message text in short windows, never the repeated context
// of every request. The cursor resumes within a message shared by many
// sessions. Positional parameters keep punctuation and wildcards literal.
func searchHistory(ctx context.Context, tx *sql.Tx, q historyQuery) (historyList, error) {
	var page historyList
	filter, ok := map[string]string{
		"": "1", "user": "role='user'", "assistant": "role='assistant' AND kind='text'",
		"tool": "kind IN ('tool_result','tool_use')",
	}[q.Scope]
	if !ok {
		return page, errHistoryQuery
	}
	if q.Before == 0 {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(id),0) FROM messages").Scan(&q.Before); err != nil {
			return page, err
		}
	}
	const batch = 768
	lo := max(q.Before-batch, 0)
	rows, err := tx.QueryContext(ctx, `SELECT id,role,kind,tool,hit,substr(text,max(1,hit-54),180)
	 FROM (SELECT id,role,kind,tool,text,CASE WHEN ?='' THEN 1 ELSE instr(lower(text),lower(?)) END AS hit FROM messages
	 WHERE id>? AND id<=? AND `+filter+`) WHERE hit>0 OR instr(lower(tool),lower(?))>0 ORDER BY id DESC LIMIT ?`,
		q.Query, q.Query, lo, q.Before, q.Query, historyPageSize+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var item historyItem
		var message int64
		if err := rows.Scan(&message, &item.Role, &item.Kind, &item.Tool, &item.Hit, &item.Preview); err != nil {
			return page, err
		}
		if message != q.Before {
			q.After = 0
		}
		// SQLite takes the other columns from the row with the minimum
		// request ID. The same words can occur in unrelated conversations.
		refs, err := tx.QueryContext(ctx, `SELECT min(r.id),r.started,r.caller,r.agent,r.model,p.position
		 FROM parts p JOIN requests r ON p.request_id=r.id WHERE p.message_id=?
		 GROUP BY r.caller,r.session,CASE WHEN r.session='' THEN r.id END
		 HAVING min(r.id)>? ORDER BY min(r.id) LIMIT ?`, message, q.After, historyPageSize+1-len(page.Items))
		if err != nil {
			return page, err
		}
		for refs.Next() {
			if len(page.Items) == historyPageSize {
				refs.Close()
				page.Before, page.After = message, q.After
				return page, nil
			}
			if err := refs.Scan(&item.ID, &item.Started, &item.Caller, &item.Agent, &item.Model, &item.Position); err != nil {
				refs.Close()
				return page, err
			}
			page.Items = append(page.Items, item)
			q.After = item.ID
		}
		refs.Close()
		if err := refs.Err(); err != nil {
			return page, err
		}
	}
	page.Before = lo
	return page, rows.Err()
}

type historyTurn struct {
	ID         int64  `json:"id"`
	Started    string `json:"started"`
	Model      string `json:"model"`
	Provider   string `json:"provider"`
	Agent      string `json:"agent"`
	Status     int    `json:"status"`
	Partial    bool   `json:"partial"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cacheRead"`
	CacheWrite int64  `json:"cacheWrite"`
	Reasoning  int64  `json:"reasoning"`
	historyMessages
}

type conversationPage struct {
	Caller  string        `json:"caller"`
	Session string        `json:"session"`
	Count   int           `json:"count"`
	Input   int64         `json:"input"`
	Output  int64         `json:"output"`
	Turns   []historyTurn `json:"turns"`
	Older   int64         `json:"older,omitempty"`
	Newer   int64         `json:"newer,omitempty"`
}

// An anchor from the result list ends the window. The two navigation
// buttons take the reader one whole window in either direction.
func readConversation(ctx context.Context, tx *sql.Tx, q historyQuery) (conversationPage, error) {
	var page conversationPage
	var started string
	err := tx.QueryRowContext(ctx, `SELECT caller,session,started FROM requests WHERE id=?`, q.Request).Scan(&page.Caller, &page.Session, &started)
	if err != nil {
		return page, err
	}
	condition, args := "id=?", []any{q.Request}
	if page.Session != "" {
		condition, args = "session=? AND caller=?", []any{page.Session, page.Caller}
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*),sum(input_tokens),sum(output_tokens) FROM requests WHERE `+condition, args...).Scan(&page.Count, &page.Input, &page.Output)
	if err != nil {
		return page, err
	}
	// Forward pages start strictly after the last rendered request. This
	// keeps a short final page from reaching back into earlier history.
	window := " AND (started,id)<=(?,?) ORDER BY started DESC,id DESC"
	if q.Forward {
		window = " AND (started,id)>(?,?) ORDER BY started,id"
	} else if page.Session != "" {
		var newer bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM requests
		 WHERE session=? AND caller=? AND (started,id)>(?,?))`,
			page.Session, page.Caller, started, q.Request).Scan(&newer)
		if err != nil {
			return page, err
		}
		if newer {
			page.Newer = q.Request
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,started,model,provider,agent,http_status,partial,input_tokens,
	 output_tokens,cache_read,cache_write,reasoning_tokens FROM requests WHERE `+condition+window+" LIMIT ?",
		append(args, started, q.Request, historyWindow+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var turn historyTurn
		if err := rows.Scan(&turn.ID, &turn.Started, &turn.Model, &turn.Provider, &turn.Agent, &turn.Status, &turn.Partial, &turn.Input, &turn.Output, &turn.CacheRead, &turn.CacheWrite, &turn.Reasoning); err != nil {
			return page, err
		}
		if len(page.Turns) == historyWindow {
			if q.Forward {
				page.Newer = page.Turns[len(page.Turns)-1].ID
			} else {
				page.Older = turn.ID
			}
			break
		}
		page.Turns = append(page.Turns, turn)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	rows.Close()
	if !q.Forward {
		slices.Reverse(page.Turns)
	}
	for i, turn := range page.Turns {
		parts, err := readHistoryParts(ctx, tx, turn.ID, 0, false, false)
		if err != nil {
			return page, err
		}
		// When a match falls outside the folded tail, open the original
		// context at that position with paging in both directions.
		if turn.ID == q.Request && q.Focus != nil && !slices.ContainsFunc(parts.Parts, func(p historyPart) bool {
			return p.Position == *q.Focus
		}) {
			parts, err = readHistoryParts(ctx, tx, turn.ID, *q.Focus, true, true)
			if err != nil {
				return page, err
			}
		}
		page.Turns[i].historyMessages = parts
	}
	return page, nil
}

type historyPart struct {
	Position int    `json:"position"`
	Role     string `json:"role"`
	Kind     string `json:"kind"`
	Tool     string `json:"tool,omitempty"`
	ToolID   string `json:"toolId,omitempty"`
	Text     string `json:"text"`
	More     bool   `json:"more,omitempty"`
}

type historyMessages struct {
	Parts   []historyPart `json:"parts"`
	Earlier int           `json:"earlier,omitempty"`
	Later   int           `json:"later,omitempty"`
	Folded  bool          `json:"folded,omitempty"`
}

// A client's next input often repeats the last exchange, including its
// reply. Compare occurrence counts to keep a deliberately repeated prompt.
// Preserve all outputs, and allow the reader to inspect the original input.
func readHistoryParts(ctx context.Context, tx *sql.Tx, id int64, position int, full, forward bool) (historyMessages, error) {
	var data historyMessages
	var previous int64
	if forward && !full {
		return data, errHistoryQuery
	}
	if !full {
		err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT b.id FROM requests b
		 WHERE b.session=a.session AND b.caller=a.caller AND a.session!=''
		 AND (b.started,b.id)<(a.started,a.id) ORDER BY b.started DESC,b.id DESC LIMIT 1),0)
		 FROM requests a WHERE a.id=?`, id).Scan(&previous)
		if err != nil {
			return data, err
		}
	}
	comparison, order := "<", " DESC"
	if forward {
		comparison, order = ">=", " ASC"
		data.Earlier = position
	} else if position == 0 {
		position = 1 << 30
	}
	// Select a bounded page of IDs before fetching any message bodies.
	rows, err := tx.QueryContext(ctx, `WITH prior AS (
	  SELECT message_id,count(*) n FROM parts WHERE request_id=? GROUP BY message_id
	 ), current AS (
	  SELECT position,output,message_id,row_number() OVER (PARTITION BY output,message_id ORDER BY position) n
	  FROM parts WHERE request_id=? AND position`+comparison+`?
	 ), visible AS MATERIALIZED (
	  SELECT c.position,c.message_id FROM current c LEFT JOIN prior p USING(message_id)
	  WHERE c.output=1 OR c.n>coalesce(p.n,0) ORDER BY c.position`+order+` LIMIT ?
	 )
	 SELECT v.position,m.role,m.kind,m.tool,m.tool_id,substr(m.text,1,?),length(m.text)>?
	 FROM visible v JOIN messages m ON m.id=v.message_id ORDER BY v.position`+order,
		previous, id, position, historyParts+1, historyPreview, historyPreview)
	if err != nil {
		return data, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(data.Parts) == historyParts {
			if forward {
				data.Later = data.Parts[len(data.Parts)-1].Position + 1
			} else {
				data.Earlier = data.Parts[len(data.Parts)-1].Position
			}
			break
		}
		var part historyPart
		if err := rows.Scan(&part.Position, &part.Role, &part.Kind, &part.Tool, &part.ToolID, &part.Text, &part.More); err != nil {
			return data, err
		}
		data.Parts = append(data.Parts, part)
	}
	if err := rows.Err(); err != nil {
		return data, err
	}
	if !forward {
		slices.Reverse(data.Parts)
	}
	data.Folded = previous != 0
	return data, nil
}
