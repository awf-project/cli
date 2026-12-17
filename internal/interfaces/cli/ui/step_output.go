package ui

import (
	"bytes"
	"io"
	"strings"
)

const (
	maxStepLineBytes     = 64 << 10
	maxBufferedStepBytes = 1 << 20
)

// NewStepOutput returns an isolated writer and a callback that finishes its output.
// Long lines and buffered steps retain bounded text and mark any truncation.
func (w *PrefixedWriter) NewStepOutput(buffered bool) (writer io.Writer, finish func()) {
	line := &stepLineOutput{out: w.out, prefix: w.buildPrefix()}
	if !buffered {
		return line, line.finish
	}
	var pending limitedText
	return &bufferedStepOutput{pending: &pending}, func() {
		line.write(pending.data.Bytes())
		if pending.truncated {
			line.finish()
			line.write([]byte("[output truncated]\n"))
		}
		line.finish()
	}
}

type limitedText struct {
	data      bytes.Buffer
	truncated bool
}

func (b *limitedText) append(p []byte, limit int) {
	retained := min(len(p), limit-b.data.Len())
	b.truncated = b.truncated || retained != len(p)
	b.data.Write(p[:retained])
}

type bufferedStepOutput struct {
	pending *limitedText
}

func (b *bufferedStepOutput) Write(p []byte) (int, error) {
	b.pending.append(p, maxBufferedStepBytes)
	return len(p), nil
}

type stepLineOutput struct {
	out    io.Writer
	prefix string
	line   limitedText
}

func (w *stepLineOutput) Write(p []byte) (int, error) {
	w.write(p)
	return len(p), nil
}

func (w *stepLineOutput) write(p []byte) {
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			w.line.append(p, maxStepLineBytes)
			break
		}
		w.line.append(p[:end], maxStepLineBytes)
		w.flush()
		p = p[end+1:]
	}
}

func (w *stepLineOutput) finish() {
	if w.line.data.Len() != 0 || w.line.truncated {
		w.flush()
	}
}

func (w *stepLineOutput) flush() {
	text := strings.ToValidUTF8(w.line.data.String(), "�")
	if w.line.truncated {
		text += " [line truncated]"
	}
	// A synchronized destination receives each record in one write.
	_, _ = w.out.Write([]byte(w.prefix + text + "\n"))
	w.line.data.Reset()
	w.line.truncated = false
}
