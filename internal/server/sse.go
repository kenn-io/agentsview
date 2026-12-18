package server

import (
	"encoding/json/v2"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

const sseWriteTimeout = 3 * time.Second

var sseDataBreaks = strings.NewReplacer("\r\n", "\ndata: ", "\r", "\ndata: ", "\n", "\ndata: ")

// SSEStream manages a Server-Sent Events connection.
type SSEStream struct {
	w http.ResponseWriter
	f http.Flusher
}

// Send writes an SSE event with the given name and string data.
// It returns false when the write fails.
func (s *SSEStream) Send(event, data string) bool {
	return s.send(event, data, nil)
}

// SendWithID writes an SSE event with an explicit last-event ID.
func (s *SSEStream) SendWithID(id, event, data string) bool {
	return s.send(event, data, &id)
}

func (s *SSEStream) send(event, data string, id *string) bool {
	// Apply a bounded write deadline when supported so a stalled
	// client cannot block handlers forever.
	rc := http.NewResponseController(s.w)
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	prefix := ""
	if id != nil {
		prefix = fmt.Sprintf("id: %s\n", *id)
	}
	if strings.ContainsAny(data, "\r\n") {
		data = sseDataBreaks.Replace(data)
	}
	if _, err := fmt.Fprintf(s.w, "%sevent: %s\ndata: %s\n\n", prefix, event, data); err != nil {
		log.Printf("SSE write error for %q: %v", event, err)
		return false
	}
	s.f.Flush()
	return true
}

// SendJSON writes an SSE event with JSON-serialized data.
// Logs and skips the event if marshaling fails.
func (s *SSEStream) SendJSON(event string, v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		log.Printf("SSE marshal error for %q: %v", event, err)
		return false
	}
	return s.Send(event, string(data))
}

// ForceWriteDeadlineNow asks the underlying writer (when
// supported) to expire write deadlines immediately. This is used
// during shutdown to unblock stalled writes.
func (s *SSEStream) ForceWriteDeadlineNow() {
	rc := http.NewResponseController(s.w)
	_ = rc.SetWriteDeadline(time.Now())
}
