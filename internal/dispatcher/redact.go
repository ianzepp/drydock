package dispatcher

import (
	"bytes"
	"io"
	"sync"
)

// redactor hides a token even when a subprocess writes it across write calls.
type redactor struct {
	mu      sync.Mutex
	dst     io.Writer
	secret  []byte
	pending []byte
}

func (r *redactor) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if len(r.secret) == 0 {
		_, err := r.dst.Write(p)
		return n, err
	}
	r.pending = append(r.pending, p...)
	for len(r.pending) >= len(r.secret) {
		safe := len(r.pending) - len(r.secret) + 1
		idx := bytes.Index(r.pending, r.secret)
		if idx >= 0 && idx < safe {
			if _, err := r.dst.Write(r.pending[:idx]); err != nil {
				return 0, err
			}
			if _, err := io.WriteString(r.dst, "[REDACTED]"); err != nil {
				return 0, err
			}
			r.pending = r.pending[idx+len(r.secret):]
		} else {
			if _, err := r.dst.Write(r.pending[:safe]); err != nil {
				return 0, err
			}
			r.pending = r.pending[safe:]
		}
	}

	return n, nil
}
func (r *redactor) flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.dst.Write(r.pending)
	r.pending = nil
	return err
}
