package monitor

type OutputSink interface {
	Handle(e AgentEvent)
	Name() string
}

// SessionFlusher is an optional interface for sinks that buffer content
// within a session's poll cycle and need to be flushed at the end.
type SessionFlusher interface {
	FlushSession(windowID string)
}

// AckSessionFlusher is a SessionFlusher that reports whether the buffered
// batch is durably persisted. The monitor advances a destructive transcript
// source's watermark only when every such sink acks.
type AckSessionFlusher interface {
	FlushSessionAcked(windowID string) bool
}

type MultiSink struct {
	sinks []OutputSink
}

func NewMultiSink() *MultiSink { return &MultiSink{} }

func (ms *MultiSink) Add(s OutputSink) { ms.sinks = append(ms.sinks, s) }

func (ms *MultiSink) Emit(e AgentEvent) {
	for _, s := range ms.sinks {
		s.Handle(e)
	}
}

// FlushSession calls FlushSession on any sinks that implement SessionFlusher.
func (ms *MultiSink) FlushSession(windowID string) {
	for _, s := range ms.sinks {
		if f, ok := s.(SessionFlusher); ok {
			f.FlushSession(windowID)
		}
	}
}

// FlushSessionAcked flushes every buffering sink and reports whether all
// persistence sinks acknowledged. Sinks without an ack contract (Telegram is
// a no-op, tool events are best-effort notifications) do not gate the
// transcript watermark.
func (ms *MultiSink) FlushSessionAcked(windowID string) bool {
	ok := true
	for _, s := range ms.sinks {
		if f, acked := s.(AckSessionFlusher); acked {
			if !f.FlushSessionAcked(windowID) {
				ok = false
			}
			continue
		}
		if f, hasFlush := s.(SessionFlusher); hasFlush {
			f.FlushSession(windowID)
		}
	}
	return ok
}
