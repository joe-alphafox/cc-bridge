package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Resident sessions (SDK backend): after a reply that ends the turn, the
// session's Claude Code process keeps running and waits for the next user
// message, as in an interactive session. A request whose history is exactly
// the conversation the process holds (the previous request's messages plus
// the reply the bridge sent) only sends its new message to it.
//
// The Messages API is stateless, so the client decides what comes next. When
// the history differs, or anything the process was started with, the request
// is answered by a new process from the transcript or a session file, as in
// the CLI backend.
//
// Between a client's tool calls the process waits in the park pool instead.

// residentSettle bounds the wait for Claude Code to finish a turn whose
// reply the client already has.
const residentSettle = 30 * time.Second

// residentRun is a process waiting for the next user message.
type residentRun struct {
	p        *cliProcess
	key      string // conversationKey of the conversation it holds
	settings string // residentSettings it was started with
	turns    int    // user turns it answered
	used     time.Time
	timer    *time.Timer

	settled chan struct{} // closed once the turn is over; ok is set then
	ok      bool
	claimed bool // a request took it from the pool (protected by pool.mu)
}

// residentPool holds resident runs. A zero max disables it.
type residentPool struct {
	mu   sync.Mutex
	max  int
	ttl  time.Duration
	runs map[string]*residentRun // by key

	kept, continued, changed, lost, expired, evicted int64
}

func newResidentPool(max int, ttl time.Duration) *residentPool {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &residentPool{max: max, ttl: ttl, runs: map[string]*residentRun{}}
}

func (rp *residentPool) enabled() bool { return rp != nil && rp.max > 0 }

// residentSettings identifies what a process cannot change once started. The
// model and the system prompt are part of the conversation key.
func residentSettings(spec runSpec) string {
	data, _ := json.Marshal(map[string]interface{}{
		"effort": spec.Effort, "display": spec.ThinkingDisplay, "max_tokens": spec.MaxTokens, "tools": spec.ClientTools,
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// add keeps run waiting for its conversation's next message. The caller then
// starts settle.
func (rp *residentPool) add(run *residentRun) {
	run.used, run.settled = time.Now(), make(chan struct{})
	var drop []*residentRun
	rp.mu.Lock()
	if old := rp.runs[run.key]; old != nil {
		delete(rp.runs, old.key)
		drop = append(drop, old)
	}
	for len(rp.runs) >= rp.max {
		v := rp.victim()
		delete(rp.runs, v.key)
		drop = append(drop, v)
		rp.evicted++
	}
	rp.runs[run.key] = run
	rp.kept++
	run.timer = time.AfterFunc(rp.ttl, func() {
		if rp.remove(run, &rp.expired) {
			debugLog("Resident session expired")
			run.p.stop()
		}
	})
	rp.mu.Unlock()
	for _, r := range drop {
		r.timer.Stop()
		r.p.stop()
	}
}

// victim is the run to stop when the pool is full: the least recently used
// of those that answered a single turn, if any. Clients send many one-off
// requests (titles, summaries) whose processes nobody comes back to.
func (rp *residentPool) victim() *residentRun {
	var v *residentRun
	for _, r := range rp.runs {
		if v == nil || (r.turns == 1) != (v.turns == 1) && r.turns == 1 || (r.turns == 1) == (v.turns == 1) && r.used.Before(v.used) {
			v = r
		}
	}
	return v
}

// remove takes run out of the pool, counting it in n (nil: not counted), and
// reports whether it was there.
func (rp *residentPool) remove(run *residentRun, n *int64) bool {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if rp.runs[run.key] != run {
		return false
	}
	delete(rp.runs, run.key)
	run.timer.Stop()
	if n != nil {
		*n++
	}
	return true
}

// settle reads the rest of the turn, up to its result line: only then is the
// process ready for another message.
func (rp *residentPool) settle(run *residentRun) {
	limit := time.AfterFunc(residentSettle, run.p.kill)
	defer limit.Stop()
	for {
		line, err := run.p.next()
		if err != nil {
			break
		}
		if line.Type == "result" {
			run.ok = !line.IsError
			break
		}
	}
	close(run.settled)
	if !run.ok && rp.remove(run, &rp.lost) {
		run.p.stop()
	}
}

// take removes and returns the run that holds the conversation key and was
// started with settings, once it is ready, or nil.
func (rp *residentPool) take(key, settings string, done <-chan struct{}) *residentRun {
	rp.mu.Lock()
	run := rp.runs[key]
	rp.mu.Unlock()
	if run == nil {
		return nil
	}
	select {
	case <-run.settled:
	case <-done:
		return nil
	}
	if run.settings != settings {
		// Left to the caller, which resumes its transcript and then stops it.
		return nil
	}
	if !rp.claim(run) {
		return nil // ended, or another request took it
	}
	if !run.ok || !run.idle() {
		run.p.stop()
		rp.count(&rp.lost)
		return nil
	}
	rp.count(&rp.continued)
	return run
}

// claim removes run from the pool and marks it as taken by one request. A
// transcript caller that later finds the run gone can tell an expired run
// (whose transcript is safe to resume) from one another request now owns.
func (rp *residentPool) claim(run *residentRun) bool {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if rp.runs[run.key] != run {
		return false
	}
	delete(rp.runs, run.key)
	run.timer.Stop()
	run.claimed = true
	return true
}

// taken reports whether another request claimed run. Protected by pool.mu so
// it is ordered with claim.
func (rp *residentPool) taken(run *residentRun) bool {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	return run.claimed
}

func (rp *residentPool) count(n *int64) {
	rp.mu.Lock()
	*n++
	rp.mu.Unlock()
}

// idle drops what the process printed since its turn ended and reports
// whether it stayed idle: a process that called the model on its own no
// longer holds the client's conversation.
func (r *residentRun) idle() bool {
	select {
	case <-r.p.sdk.done:
		return false
	default:
	}
	for _, raw := range r.p.sdk.pending() {
		var line cliLine
		if json.Unmarshal(raw, &line) == nil && (line.Type == "stream_event" || line.Type == "assistant") {
			return false
		}
	}
	return true
}

// release stops run, if it still waits: its transcript is resumed instead. It
// reports whether this caller actually removed the run; false means it was
// already removed (expired, or claimed by another request; see taken).
func (rp *residentPool) release(run *residentRun) bool {
	if rp.remove(run, &rp.changed) {
		run.p.stop()
		return true
	}
	return false
}

// closeAll stops every resident run (shutdown).
func (rp *residentPool) closeAll() {
	if rp == nil {
		return
	}
	rp.mu.Lock()
	runs := rp.runs
	rp.runs = map[string]*residentRun{}
	rp.mu.Unlock()
	for _, r := range runs {
		r.timer.Stop()
		r.p.stop()
	}
}

// say sends the client's next message to the process.
func (r *residentRun) say(message []byte) error {
	if r.p.sdk == nil {
		return errors.New("not an SDK session")
	}
	return r.p.sdk.say(message)
}

// residentStats is the pool's state for /stats.
type residentStats struct {
	Enabled   bool  `json:"enabled"`
	Waiting   int   `json:"waiting"`
	Kept      int64 `json:"kept"`
	Continued int64 `json:"continued"`
	Changed   int64 `json:"changed"`
	Lost      int64 `json:"lost"`
	Expired   int64 `json:"expired"`
	Evicted   int64 `json:"evicted"`
}

func (rp *residentPool) stats() residentStats {
	if rp == nil {
		return residentStats{}
	}
	rp.mu.Lock()
	defer rp.mu.Unlock()
	return residentStats{Enabled: rp.max > 0, Waiting: len(rp.runs), Kept: rp.kept, Continued: rp.continued,
		Changed: rp.changed, Lost: rp.lost, Expired: rp.expired, Evicted: rp.evicted}
}
