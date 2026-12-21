package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dockerTruncationMarker = "[output truncated]"

func dockerMultiplexFrame(stream byte, payload []byte) []byte {
	frame := make([]byte, 8+len(payload))
	frame[0] = stream
	//nolint:gosec // Fixed test fixtures remain below the Docker uint32 frame limit.
	binary.BigEndian.PutUint32(frame[4:8], uint32(uint64(len(payload))))
	copy(frame[8:], payload)
	return frame
}

type multiplexPayload struct {
	body         []byte
	decodedBytes int
}

// dockerMultiplexPayload produces exactly size decoded stdout bytes. The framed
// body is intentionally larger because every Docker multiplex frame has an
// eight-byte header; benchmarks report that actual framed byte count.
func dockerMultiplexPayload(size int) multiplexPayload {
	var body bytes.Buffer
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 2048)
	decodedBytes := 0
	for decodedBytes < size {
		remaining := size - decodedBytes
		if remaining > len(chunk) {
			remaining = len(chunk)
		}
		body.Write(dockerMultiplexFrame(1, chunk[:remaining]))
		decodedBytes += remaining
	}
	return multiplexPayload{body: body.Bytes(), decodedBytes: decodedBytes}
}

func newLogsEngineClient(t testing.TB, body []byte, started chan<- struct{}, release <-chan struct{}) EngineClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !strings.HasSuffix(request.URL.Path, "/logs") {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		writer.WriteHeader(http.StatusOK)
		if started != nil {
			_, _ = writer.Write(body[:min(len(body), 16)])
			writer.(http.Flusher).Flush()
			close(started)
			<-release
			_, _ = writer.Write(body[min(len(body), 16):])
			return
		}
		_, _ = writer.Write(body)
	}))
	t.Cleanup(server.Close)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client
}

func TestDockerStreamsSeparateAndBoundOutput(t *testing.T) {
	stdout := append([]byte("stdout-before-cap\n"), bytes.Repeat([]byte("o"), maxCapturedOutputBytes)...)
	stderr := bytes.Repeat([]byte("e"), maxCapturedOutputBytes)
	body := append(dockerMultiplexFrame(1, stdout), dockerMultiplexFrame(2, stderr)...)
	started := make(chan struct{})
	release := make(chan struct{})
	client := newLogsEngineClient(t, body, started, release)

	completed := make(chan struct {
		output CapturedOutput
		err    error
	}, 1)
	go func() {
		output, err := client.Capture(context.Background(), "container-id")
		completed <- struct {
			output CapturedOutput
			err    error
		}{output: output, err: err}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("capture did not begin reading before the Engine stream closed")
	}
	select {
	case <-completed:
		t.Fatal("capture returned before the Engine stream closed")
	default:
	}
	close(release)
	outcome := <-completed
	require.NoError(t, outcome.err)
	assert.Len(t, outcome.output.Stdout, maxCapturedOutputBytes)
	assert.Len(t, outcome.output.Stderr, maxCapturedOutputBytes)
	assert.True(t, strings.HasPrefix(outcome.output.Stdout, "stdout-before-cap\n"))
	assert.True(t, strings.HasSuffix(outcome.output.Stdout, dockerTruncationMarker))
	assert.Equal(t, strings.Repeat("e", maxCapturedOutputBytes), outcome.output.Stderr)

	t.Run("malformed frame", func(t *testing.T) {
		malformed := dockerMultiplexFrame(1, []byte("short"))
		malformed = malformed[:len(malformed)-2]
		badClient := newLogsEngineClient(t, malformed, nil, nil)
		output, err := badClient.Capture(context.Background(), "container-id")
		assert.Equal(t, CapturedOutput{}, output)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	})
}

func TestDockerStreamsForwardFragmentsBeforeCompletion(t *testing.T) {
	reader, writer := io.Pipe()
	firstDelivered := make(chan sdk.ExecutionOutput, 1)
	completed := make(chan struct {
		output CapturedOutput
		err    error
	}, 1)
	go func() {
		output, err := decodeDockerMultiplexWithOutput(reader, maxCapturedOutputBytes, func(output sdk.ExecutionOutput) {
			firstDelivered <- output
		})
		completed <- struct {
			output CapturedOutput
			err    error
		}{output: output, err: err}
	}()

	firstWrite := make(chan error, 1)
	go func() {
		_, err := writer.Write(dockerMultiplexFrame(1, []byte("first stdout")))
		firstWrite <- err
	}()
	select {
	case output := <-firstDelivered:
		assert.Equal(t, sdk.ExecutionOutputStreamStdout, output.Stream)
		assert.Equal(t, []byte("first stdout"), output.Data)
	case outcome := <-completed:
		require.NoError(t, outcome.err)
		t.Fatal("decoder completed without forwarding the first Docker output fragment")
	case <-time.After(time.Second):
		t.Fatal("first Docker output fragment was not forwarded before stream completion")
	}
	require.NoError(t, <-firstWrite)
	select {
	case <-completed:
		t.Fatal("decoder completed while the Docker stream remained open")
	default:
	}

	_, err := writer.Write(dockerMultiplexFrame(2, []byte("final stderr")))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	outcome := <-completed
	require.NoError(t, outcome.err)
	assert.Equal(t, CapturedOutput{Stdout: "first stdout", Stderr: "final stderr"}, outcome.output)
}

func TestDockerStreamsForwardLargeFrameInBoundedChunks(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), maxCapturedOutputBytes+1)
	var forwarded int
	output, err := decodeDockerMultiplexWithOutput(
		bytes.NewReader(dockerMultiplexFrame(1, payload)), maxCapturedOutputBytes,
		func(event sdk.ExecutionOutput) {
			assert.LessOrEqual(t, len(event.Data), sdk.MaxExecutionOutputChunkSize)
			forwarded += len(event.Data)
		},
	)
	require.NoError(t, err)
	assert.Equal(t, len(payload), forwarded)
	assert.Len(t, output.Stdout, maxCapturedOutputBytes)
	assert.True(t, strings.HasSuffix(output.Stdout, dockerTruncationMarker))
}

func TestDockerStreamsRejectOversizedIncompleteFrameWithoutForwarding(t *testing.T) {
	header := make([]byte, 8)
	header[0] = 1
	binary.BigEndian.PutUint32(header[4:], ^uint32(0))
	forwarded := 0

	output, err := decodeDockerMultiplexWithOutput(bytes.NewReader(header), maxCapturedOutputBytes, func(sdk.ExecutionOutput) {
		forwarded++
	})

	assert.Equal(t, CapturedOutput{}, output)
	assert.Error(t, err)
	assert.Zero(t, forwarded)
}

// Run with: go test ./plugins/docker -run '^$' -bench '^BenchmarkDockerStreamsBoundedCapture$' -benchmem -count=5
func BenchmarkDockerStreamsBoundedCapture(b *testing.B) {
	for _, size := range []int{1 << 20, 64 << 20} {
		b.Run(fmt.Sprintf("input_%dMiB", size>>20), func(b *testing.B) {
			payload := dockerMultiplexPayload(size)
			client := newLogsEngineClient(b, payload.body, nil, nil)
			b.SetBytes(int64(len(payload.body)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				output, err := client.Capture(context.Background(), "container-id")
				if err != nil {
					b.Fatal(err)
				}
				if len(output.Stdout) > maxCapturedOutputBytes || len(output.Stderr) > maxCapturedOutputBytes || len(output.Stdout)+len(output.Stderr) > 2*maxCapturedOutputBytes {
					b.Fatalf("retained output exceeded cap: stdout=%d stderr=%d", len(output.Stdout), len(output.Stderr))
				}
				expectedLength := min(payload.decodedBytes, maxCapturedOutputBytes)
				if len(output.Stdout) != expectedLength {
					b.Fatalf("retained stdout length = %d, want %d", len(output.Stdout), expectedLength)
				}
				if payload.decodedBytes > maxCapturedOutputBytes && !strings.HasSuffix(output.Stdout, dockerTruncationMarker) {
					b.Fatal("truncated stdout does not end with the deterministic marker")
				}
			}
		})
	}
}

var _ io.Reader = (*bytes.Reader)(nil)

func TestCapturedOutputIsValidUTF8AtTruncationBoundary(t *testing.T) {
	stream := boundedStream{limit: len(dockerStreamTruncationMarker) + 3}
	stream.write([]byte("abé" + strings.Repeat("x", 30)))
	assert.Equal(t, "ab"+dockerStreamTruncationMarker, stream.String())

	binaryOutput := boundedStream{limit: 100}
	binaryOutput.write([]byte{'a', 0xff, 'b'})
	assert.Equal(t, "a?b", binaryOutput.String())
}
