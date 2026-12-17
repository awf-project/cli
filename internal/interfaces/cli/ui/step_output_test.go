package ui_test

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/stretchr/testify/require"
)

func TestPrefixedWriterKeepsLongRecordsSeparate(t *testing.T) {
	var output bytes.Buffer
	colorizer := ui.NewColorizer(false)
	stdout := ui.NewPrefixedWriter(&output, ui.PrefixStdout, "", colorizer)
	stderr := ui.NewPrefixedWriter(&output, ui.PrefixStderr, "", colorizer)
	long := strings.Repeat("x", (64<<10)+1)
	_, _ = stdout.Write([]byte(long))
	_, _ = stderr.Write([]byte("other\n"))
	_, _ = stdout.Write([]byte("end\n"))
	require.Equal(t, "[ERR] other\n[OUT] "+long+"end\n", output.String())
}

func TestBufferedStepOutputPublishesValidTextAfterTruncation(t *testing.T) {
	var output bytes.Buffer
	stdout := ui.NewPrefixedWriter(&output, ui.PrefixStdout, "", ui.NewColorizer(false))
	writer, finish := stdout.NewStepOutput(true)
	const limit = 1 << 20
	_, err := writer.Write([]byte(strings.Repeat("x", limit-2) + "\né"))
	require.NoError(t, err)
	require.Empty(t, output.String())
	finish()
	require.True(t, utf8.ValidString(output.String()))
	require.Contains(t, output.String(), "[output truncated]")
}
