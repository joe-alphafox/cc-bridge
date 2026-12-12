package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeBenchTranscript writes a transcript of about size bytes shaped like a
// long Claude Code session (measured on a bridge: 91% of the bytes are user
// entries carrying tool results), and returns its path.
func writeBenchTranscript(tb testing.TB, size int) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench.jsonl")
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	result := strings.Repeat("line of a file the client read\n", 1300) // about 40 KB
	written := 0
	for i := 0; written < size; i++ {
		asst, _ := json.Marshal(map[string]interface{}{
			"type": "assistant", "uuid": fmt.Sprintf("a%d", i), "apiBlockIndex": 0,
			"message": map[string]interface{}{"id": fmt.Sprintf("msg_old%d", i), "role": "assistant",
				"content": []interface{}{map[string]interface{}{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": "Read", "input": map[string]interface{}{"file_path": "/work/x"}}}},
		})
		user, _ := json.Marshal(map[string]interface{}{
			"type": "user", "uuid": fmt.Sprintf("u%d", i), "parentUuid": fmt.Sprintf("a%d", i),
			"message":       map[string]interface{}{"role": "user", "content": []interface{}{map[string]interface{}{"type": "tool_result", "tool_use_id": fmt.Sprintf("toolu_%d", i), "content": result}}},
			"toolUseResult": result,
		})
		for _, line := range [][]byte{asst, user} {
			n, err := f.Write(append(line, '\n'))
			if err != nil {
				tb.Fatal(err)
			}
			written += n
		}
	}
	return path
}

// BenchmarkReplyPoll is one poll of the flush wait on an 18 MB transcript
// while the CLI appends to it but has not written the reply yet (the common
// case: the CLI writes the reply about a second after printing it, about
// three seconds after tool calls; the wait polls every
// transcriptPollInterval). Each iteration appends one 2 KB line first.
func BenchmarkReplyPoll(b *testing.B) {
	path := writeBenchTranscript(b, 18<<20)
	fi, _ := os.Stat(path)
	scan := newReplyScan(path, fi.Size(), "msg_new")
	line := []byte(`{"type":"attachment","uuid":"x","attachment":{"type":"date","content":"` + strings.Repeat("x", 2000) + "\"}}\n")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f.Write(line)
		if scan.poll(2) {
			b.Fatal("no reply expected")
		}
	}
}

// BenchmarkReplyPollFromStart reads the whole 18 MB transcript, as every
// poll did before polls kept their offset (and as a poll does when the
// file was rewritten).
func BenchmarkReplyPollFromStart(b *testing.B) {
	path := writeBenchTranscript(b, 18<<20)
	fi, _ := os.Stat(path)
	b.SetBytes(fi.Size())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if newReplyScan(path, 0, "msg_new").poll(2) {
			b.Fatal("no reply expected")
		}
	}
}
