package envai

import (
	"strings"
	"time"
)

const (
	clientInferenceDeltaBatchBytes = 4 << 10
	clientInferenceDeltaBatchDelay = 40 * time.Millisecond
	clientInferenceTimedDeltaLimit = 512
)

type clientInferenceDeltaBatcher struct {
	pending   strings.Builder
	send      func(string)
	lastFlush time.Time
	sent      int
}

func (b *clientInferenceDeltaBatcher) add(delta string) {
	if delta == "" {
		return
	}
	b.pending.WriteString(delta)
	if b.pending.Len() >= clientInferenceDeltaBatchBytes ||
		(b.sent < clientInferenceTimedDeltaLimit && time.Since(b.lastFlush) >= clientInferenceDeltaBatchDelay) {
		b.flush()
	}
}

func (b *clientInferenceDeltaBatcher) flush() {
	if b.pending.Len() == 0 {
		return
	}
	b.send(b.pending.String())
	b.pending.Reset()
	b.sent++
	b.lastFlush = time.Now()
}
