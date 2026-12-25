package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Transcript reuse: with session persistence, the CLI writes its own
// transcript of every run (the conversation plus the context it recorded:
// environment, model, tool and skill listings, prompt snapshots). On resume
// the CLI replays earlier thinking only after context it recorded itself, so
// a session file the bridge writes from the client's messages loses the
// model's earlier thinking, and the history after it misses the prompt cache
// once. When a request's history is exactly the previous request's messages
// plus the reply the bridge sent (what Claude Code sends turn after turn),
// the bridge resumes the CLI's own transcript of that run instead: the new
// user message goes on stdin, tool results are appended to the transcript
// and answered as an interrupted turn.
//
// A transcript is registered once the CLI has written the reply to it: the
// CLI writes the reply after printing it, so the bridge keeps the CLI
// running until the reply is on disk (Config.TranscriptFlush), then stops
// it. A follow-up that arrives earlier waits for that. Anything else (an
// edited history, another bridge process, an expired or evicted transcript)
// falls back to a session file written from the client's messages; the
// CLI's transcript of that run is registered in turn, so the next request
// can reuse it.

// defaultTranscriptFlush bounds the wait for the CLI to write the reply to
// its transcript.
const defaultTranscriptFlush = 5 * time.Second

const transcriptPollInterval = 25 * time.Millisecond

// transcriptEntry is a registered transcript. ready is closed once the flush
// check ended; ok tells whether the transcript holds the reply.
type transcriptEntry struct {
	key       string
	path      string
	ok        bool
	ready     chan struct{}
	parkCalls string       // calls of the parked CLI still writing to it, or ""
	resident  *residentRun // the resident session still writing to it, or nil
	created   time.Time
	timer     *time.Timer
}

// wait waits for the flush check, at most until ctx ends.
func (e *transcriptEntry) wait(done <-chan struct{}) bool {
	select {
	case <-e.ready:
		return e.ok
	case <-done:
		return false
	}
}

// transcriptStore holds registered transcripts by conversation key. The
// store owns their files: an entry that expires or is evicted removes its
// file; take hands the file over to the request.
type transcriptStore struct {
	mu      sync.Mutex
	max     int
	ttl     time.Duration
	entries map[string]*transcriptEntry

	stored, reused, missed, unflushed, expired, evicted int64
}

func newTranscriptStore(max int, ttl time.Duration) *transcriptStore {
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &transcriptStore{max: max, ttl: ttl, entries: map[string]*transcriptEntry{}}
}

func (ts *transcriptStore) enabled() bool { return ts != nil && ts.max > 0 }

// add registers a pending entry for key (its file follows with resolve) and
// evicts the oldest entries beyond max.
func (ts *transcriptStore) add(key, parkCalls string, resident *residentRun) *transcriptEntry {
	e := &transcriptEntry{key: key, ready: make(chan struct{}), parkCalls: parkCalls, resident: resident, created: time.Now()}
	var drop []*transcriptEntry
	ts.mu.Lock()
	if old := ts.entries[key]; old != nil {
		drop = append(drop, old)
	}
	ts.entries[key] = e
	for len(ts.entries) > ts.max {
		var oldest *transcriptEntry
		for _, x := range ts.entries {
			if oldest == nil || x.created.Before(oldest.created) {
				oldest = x
			}
		}
		delete(ts.entries, oldest.key)
		drop = append(drop, oldest)
		ts.evicted++
	}
	e.timer = time.AfterFunc(ts.ttl, func() {
		ts.mu.Lock()
		current := ts.entries[key] == e
		if current {
			delete(ts.entries, key)
			ts.expired++
		}
		ts.mu.Unlock()
		if current {
			e.discard()
		}
	})
	ts.mu.Unlock()
	for _, x := range drop {
		x.timer.Stop()
		x.discard()
	}
	return e
}

// resolve records the flush check of e: the transcript at path holds the
// reply (ok) or not. An entry that did not get its reply is dropped.
func (ts *transcriptStore) resolve(e *transcriptEntry, path string, ok bool) {
	e.path, e.ok = path, ok
	close(e.ready)
	if ok {
		ts.mu.Lock()
		ts.stored++
		ts.mu.Unlock()
		return
	}
	ts.mu.Lock()
	current := ts.entries[e.key] == e
	if current {
		delete(ts.entries, e.key)
	}
	ts.unflushed++
	ts.mu.Unlock()
	if current {
		e.timer.Stop()
	}
	removeTranscript(path)
}

// take removes and returns the entry for key, or nil. The caller owns its
// file once the entry is ready and ok.
func (ts *transcriptStore) take(key string) *transcriptEntry {
	ts.mu.Lock()
	e := ts.entries[key]
	if e != nil {
		delete(ts.entries, key)
		e.timer.Stop()
		ts.reused++
	} else {
		ts.missed++
	}
	ts.mu.Unlock()
	return e
}

// closeAll forgets every entry (shutdown; the session directory goes with
// the instance directory).
func (ts *transcriptStore) closeAll() {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	entries := ts.entries
	ts.entries = map[string]*transcriptEntry{}
	ts.mu.Unlock()
	for _, e := range entries {
		e.timer.Stop()
	}
}

// discard removes the entry's file once its flush check ended.
func (e *transcriptEntry) discard() {
	go func() {
		<-e.ready
		removeTranscript(e.path)
	}()
}

// transcriptStats is the store's state for /stats.
type transcriptStats struct {
	Enabled   bool  `json:"enabled"`
	Waiting   int   `json:"waiting"`
	Stored    int64 `json:"stored"`
	Reused    int64 `json:"reused"`
	Missed    int64 `json:"missed"`
	Unflushed int64 `json:"unflushed"`
	Expired   int64 `json:"expired"`
	Evicted   int64 `json:"evicted"`
}

func (ts *transcriptStore) stats() transcriptStats {
	if ts == nil {
		return transcriptStats{}
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return transcriptStats{Enabled: ts.max > 0, Waiting: len(ts.entries), Stored: ts.stored, Reused: ts.reused,
		Missed: ts.missed, Unflushed: ts.unflushed, Expired: ts.expired, Evicted: ts.evicted}
}

func removeTranscript(path string) {
	if path != "" {
		os.Remove(path)
	}
}

// conversationKey identifies a conversation for transcript reuse: the model,
// whether client tools are native (tool blocks stay blocks in the
// transcript), and the messages in a canonical form. A request's history
// (all but its last message) has the key its previous request registered
// with its reply.
func conversationKey(model string, nativeTools bool, messages []Message) string {
	norm := make([]interface{}, len(messages))
	for i, m := range messages {
		norm[i] = []interface{}{m.Role, canonicalContent(m.Content)}
	}
	data, _ := json.Marshal(map[string]interface{}{"model": model, "native_tools": nativeTools, "messages": norm})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// canonicalContent keeps the fields of each block that identify it: what a
// client sends back of a reply, without cache_control and without the
// thinking summary (clients may drop it; the signature identifies the block).
func canonicalContent(content interface{}) []interface{} {
	var items []interface{}
	switch c := content.(type) {
	case string:
		items = []interface{}{map[string]interface{}{"type": "text", "text": c}}
	case []interface{}:
		items = c
	}
	out := []interface{}{}
	for _, item := range items {
		b, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		switch b["type"] {
		case "text":
			if s, _ := b["text"].(string); s != "" {
				out = append(out, map[string]interface{}{"type": "text", "text": s})
			}
		case "thinking":
			if sig, _ := b["signature"].(string); sig != "" {
				out = append(out, map[string]interface{}{"type": "thinking", "signature": sig})
			}
		case "redacted_thinking":
			out = append(out, map[string]interface{}{"type": "redacted_thinking", "data": b["data"]})
		case "tool_use":
			input := b["input"]
			if input == nil {
				input = map[string]interface{}{}
			}
			out = append(out, map[string]interface{}{"type": "tool_use", "id": b["id"], "name": b["name"], "input": input})
		default:
			out = append(out, withoutKey(b, "cache_control"))
		}
	}
	return out
}

// replyMessage is the reply the bridge sent, as a message a client sends back.
func replyMessage(resp *AnthropicResponse) (Message, error) {
	data, err := json.Marshal(resp.Content)
	if err != nil {
		return Message{}, err
	}
	var content []interface{}
	if err := json.Unmarshal(data, &content); err != nil {
		return Message{}, err
	}
	return Message{Role: "assistant", Content: content}, nil
}

// transcriptTicket lets a native run register the CLI's transcript of it
// for the next request of the conversation.
type transcriptTicket struct {
	model       string
	system      string // SDK backend: the system prompt (see key)
	nativeTools bool
	messages    []Message // the request's messages (system messages folded)
	// lost: the request goes to a waiting process whose transcript is gone
	// (evicted, expired or never written). The process appends to a new file
	// that lacks what came before, so that file is not kept.
	lost bool

	// path is the session file the run resumes ("" for a first message);
	// the ticket owns it until the run hands it over to the store.
	path string
	size int64 // its size before the run (a retry truncates it back)
	// marked: the message on stdin carries clientPrefixMarker, which the
	// transcript must lose before a later request resumes it.
	marked bool

	mu         sync.Mutex
	handedOver bool
	sessionIDs []string // sessions the runs started (to find first-turn files)
}

// key is the conversationKey of messages. An SDK session keeps the system
// prompt recorded in its transcript, so there a conversation whose system
// prompt changed is another one.
func (t *transcriptTicket) key(messages []Message) string {
	key := conversationKey(t.model, t.nativeTools, messages)
	if t.system != "" {
		sum := sha256.Sum256([]byte(key + t.system))
		key = hex.EncodeToString(sum[:])
	}
	return key
}

// handOver marks the files as owned by the store (or a parked run).
func (t *transcriptTicket) handOver() {
	t.mu.Lock()
	t.handedOver = true
	t.mu.Unlock()
}

func (t *transcriptTicket) noteSession(id string) {
	if id == "" {
		return
	}
	t.mu.Lock()
	t.sessionIDs = append(t.sessionIDs, id)
	t.mu.Unlock()
}

// release removes the files of a run that did not hand them over: the
// resumed session file and transcripts the CLI started in projectsDir.
func (t *transcriptTicket) release(projectsDir string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handedOver {
		return
	}
	removeTranscript(t.path)
	for _, id := range t.sessionIDs {
		if f := findProjectTranscript(projectsDir, id); f != "" {
			removeTranscript(f)
		}
	}
}

// rewind truncates the resumed file to its size before the run (a run
// retried with another model must not see what the first one appended).
func (t *transcriptTicket) rewind() {
	if t.path != "" {
		os.Truncate(t.path, t.size)
	}
}

// findProjectTranscript returns the transcript the CLI started for session
// id under projectsDir (<projectsDir>/<project>/<id>.jsonl), or "".
func findProjectTranscript(projectsDir, id string) string {
	if projectsDir == "" || id == "" || strings.ContainsAny(id, `/\*?[`) {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(projectsDir, "*", id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// replyScan follows a transcript while the CLI appends to it, looking for
// the entries of one assistant message (the CLI writes one entry per content
// block, with apiBlockIndex). Each poll reads only the lines appended since
// the previous one: a resumed transcript holds the whole conversation (tens
// of MB in a long agent session) and the reply is appended at its end, so
// reading it from the start on every poll cost milliseconds of CPU and the
// file's size in allocations each time.
type replyScan struct {
	path     string
	offset   int64 // start of the first line not read yet
	msgID    []byte
	seen     int
	maxIndex int
}

// newReplyScan starts reading path at offset (the transcript's size before
// the run: the reply can only follow it).
func newReplyScan(path string, offset int64, msgID string) *replyScan {
	return &replyScan{path: path, offset: offset, msgID: []byte(msgID), maxIndex: -1}
}

// poll reads the complete lines appended since the previous poll and reports
// whether the transcript now holds the reply's blocks upstream content
// blocks. An incomplete last line is read again on the next poll.
func (s *replyScan) poll(blocks int) bool {
	f, err := os.Open(s.path)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < s.offset {
		// Shorter than what was read: the file was rewritten; read it again.
		s.offset, s.seen, s.maxIndex = 0, 0, -1
	}
	if _, err := f.Seek(s.offset, io.SeekStart); err != nil {
		return false
	}
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break
		}
		s.offset += int64(len(line))
		s.match(line)
	}
	return s.seen >= blocks || (blocks > 0 && s.maxIndex >= blocks-1)
}

func (s *replyScan) match(line []byte) {
	if !bytes.Contains(line, s.msgID) {
		return
	}
	var e struct {
		Type          string `json:"type"`
		APIBlockIndex *int   `json:"apiBlockIndex"`
		Message       struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.ID != string(s.msgID) {
		return
	}
	s.seen++
	if e.APIBlockIndex != nil && *e.APIBlockIndex > s.maxIndex {
		s.maxIndex = *e.APIBlockIndex
	}
}

// awaitTranscript waits until the CLI wrote the reply msgID to its
// transcript: path, read from offset (its size before the run), or the file
// it started for sessionID in projectsDir. It returns the transcript's path,
// moved into sessionDir if it is elsewhere.
func awaitTranscript(path string, offset int64, projectsDir, sessionDir, sessionID, msgID string, blocks int, timeout time.Duration) (string, bool) {
	if msgID == "" || blocks <= 0 {
		return path, false
	}
	var scan *replyScan
	if path != "" {
		scan = newReplyScan(path, offset, msgID)
	}
	deadline := time.Now().Add(timeout)
	for {
		if scan == nil {
			if path = findProjectTranscript(projectsDir, sessionID); path != "" {
				scan = newReplyScan(path, 0, msgID)
			}
		}
		if scan != nil && scan.poll(blocks) {
			break
		}
		if time.Now().After(deadline) {
			return path, false
		}
		time.Sleep(transcriptPollInterval)
	}
	if sessionDir == "" || strings.HasPrefix(path, sessionDir+string(filepath.Separator)) {
		return path, true
	}
	dst := filepath.Join(sessionDir, filepath.Base(path))
	if err := moveFile(path, dst); err != nil {
		log.Printf("Keeping transcript %s failed: %v", path, err)
		return path, false
	}
	return dst, true
}

// moveFile renames src to dst, copying across file systems.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return os.Remove(src)
}

// unmarkTranscript removes cache_control from the content blocks of the user
// entries of the transcript at path: the CLI records the message sent on
// stdin as it was, with clientPrefixMarker, and resumed with it the next
// request would carry five breakpoints, which the API refuses. The bridge
// sends no other cache_control (sessionContent drops the client's), and the
// field is not part of the cached prefix, so the next request still reads
// it. Only lines holding the field are decoded and written again.
func unmarkTranscript(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(data, []byte("\n"))
	changed := false
	for i, line := range lines {
		if !bytes.Contains(line, []byte(`"cache_control"`)) {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber() // numbers are written back as they were
		var e map[string]interface{}
		if dec.Decode(&e) != nil || e["type"] != "user" {
			continue
		}
		msg, _ := e["message"].(map[string]interface{})
		blocks, _ := msg["content"].([]interface{})
		found := false
		for _, b := range blocks {
			if m, ok := b.(map[string]interface{}); ok {
				if _, has := m["cache_control"]; has {
					delete(m, "cache_control")
					found = true
				}
			}
		}
		if !found {
			continue
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(e); err != nil {
			return err
		}
		lines[i] = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		changed = true
	}
	if !changed {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp := path + ".unmark"
	if err := os.WriteFile(tmp, bytes.Join(lines, []byte("\n")), fi.Mode().Perm()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// appendToolResults appends the user message content (tool results) to the
// transcript at path, after its last assistant entry, for the CLI to answer
// as an interrupted turn.
func appendToolResults(path string, content []map[string]interface{}) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var last struct {
		UUID      string `json:"uuid"`
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
	}
	found, answered := false, false
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"tool_result"`)) {
			continue
		}
		var e struct {
			Type      string `json:"type"`
			UUID      string `json:"uuid"`
			SessionID string `json:"sessionId"`
			Cwd       string `json:"cwd"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.UUID == "" {
			continue
		}
		switch e.Type {
		case "assistant":
			last.UUID, last.SessionID, last.Cwd = e.UUID, e.SessionID, e.Cwd
			found, answered = true, false
		case "user":
			answered = answered || bytes.Contains(e.Message.Content, []byte(`"tool_result"`))
		}
	}
	if !found {
		return errors.New("no assistant entry in the transcript")
	}
	// A CLI ended while it waited for permission records its own (failed)
	// result for the call; the model would see that one.
	if answered {
		return errors.New("the transcript already holds results for the tool calls")
	}
	entry, err := json.Marshal(map[string]interface{}{
		"parentUuid": last.UUID, "isSidechain": false, "type": "user", "uuid": newUUID(),
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "userType": "external",
		"cwd": last.Cwd, "sessionId": last.SessionID,
		"message": map[string]interface{}{"role": "user", "content": content},
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		entry = append([]byte("\n"), entry...)
	}
	if _, err := f.Write(append(entry, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
