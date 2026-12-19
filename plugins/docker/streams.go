package main

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const dockerStreamTruncationMarker = "[output truncated]"

const maxDockerMultiplexFrameBytes = 64 << 20

type boundedStream struct {
	data      []byte
	limit     int
	marker    string
	truncated bool
}

func (s *boundedStream) truncationMarker() string {
	if s.marker != "" {
		return s.marker
	}
	return dockerStreamTruncationMarker
}

func (s *boundedStream) write(payload []byte) {
	remaining := s.limit - len(s.data)
	if len(payload) <= remaining && !s.truncated {
		s.data = append(s.data, payload...)
		return
	}
	s.truncated = true
	contentLimit := max(0, s.limit-len(s.truncationMarker()))
	if len(s.data) > contentLimit {
		s.data = s.data[:contentLimit]
	}
	if len(s.data) < contentLimit {
		amount := min(contentLimit-len(s.data), len(payload))
		s.data = append(s.data, payload[:amount]...)
	}
}

func (s *boundedStream) String() string {
	data := s.data
	var marker string
	if s.truncated {
		marker = s.truncationMarker()
		marker = marker[:min(len(marker), s.limit-len(data))]
		// A byte limit can split the last rune. Drop only the incomplete suffix.
		if end := lastRuneStart(data); end >= 0 && !utf8.FullRune(data[end:]) {
			data = data[:end]
		}
	}
	// The RPC result is text. Replace invalid source bytes without growing the capture.
	return strings.ToValidUTF8(string(data), "?") + marker
}

func lastRuneStart(data []byte) int {
	for i := len(data) - 1; i >= max(0, len(data)-utf8.UTFMax); i-- {
		if utf8.RuneStart(data[i]) {
			return i
		}
	}
	return -1
}

func decodeDockerMultiplex(reader io.Reader, limit int) (CapturedOutput, error) {
	return decodeDockerMultiplexWithOutput(reader, limit, nil)
}

func decodeDockerMultiplexWithOutput(reader io.Reader, limit int, write sdk.ExecutionOutputWriter) (CapturedOutput, error) {
	stdout := boundedStream{limit: limit, data: make([]byte, 0, limit)}
	stderr := boundedStream{limit: limit, data: make([]byte, 0, limit)}
	header := make([]byte, 8)
	buffer := make([]byte, 32<<10)
	for {
		_, err := io.ReadFull(reader, header)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return CapturedOutput{}, errors.New("malformed Docker multiplex header")
		}
		streamID := header[0]
		if streamID != 1 && streamID != 2 {
			return CapturedOutput{}, errors.New("invalid Docker multiplex stream")
		}
		remaining := int64(binary.BigEndian.Uint32(header[4:]))
		if remaining > maxDockerMultiplexFrameBytes {
			return CapturedOutput{}, errors.New("docker multiplex payload exceeds capture limit")
		}
		for remaining > 0 {
			amount := min(int64(len(buffer)), remaining)
			read, readErr := io.ReadFull(reader, buffer[:amount])
			if read > 0 {
				stream := sdk.ExecutionOutputStreamStdout
				if streamID == 1 {
					stdout.write(buffer[:read])
				} else {
					stderr.write(buffer[:read])
					stream = sdk.ExecutionOutputStreamStderr
				}
				if write != nil {
					write(sdk.ExecutionOutput{Stream: stream, Data: append([]byte(nil), buffer[:read]...)})
				}
				remaining -= int64(read)
			}
			if readErr != nil {
				return CapturedOutput{}, errors.New("malformed Docker multiplex payload")
			}
		}
	}
	return CapturedOutput{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}
