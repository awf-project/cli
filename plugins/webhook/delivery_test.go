package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	webhookLimit = 1 << 20
	testKey      = "key-marker"
)

func testSignature(payload string) string {
	mac := hmac.New(sha256.New, []byte(testKey))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func requirePrivateError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	for _, marker := range []string{"payload-marker", "signature-marker", testKey, "header-marker", "161e882bbba13dcd", "c6e42a042fe1efed"} {
		assert.NotContains(t, err.Error(), marker)
	}
}

func TestVerifySignedPayload(t *testing.T) {
	// Fixed OpenSSL vectors keep the oracle independent of the Go implementation.
	const (
		raw    = "  {\"payload-marker\":true} \n"
		digest = "161e882bbba13dcd98a665fe0e211b9e7020e176bca2e63d9b9d66c95a7804c6"
		legacy = "c6e42a042fe1efed580be65f77456514bb22e62e"
	)
	limit := strings.Repeat("é", webhookLimit/2)
	over := limit + "x"
	for _, tc := range []struct {
		name, payload, signature, key, algorithm, prefix, wantAlgorithm string
		valid                                                           bool
	}{
		{"default preserves whitespace", raw, digest, testKey, "", "", "sha256", true},
		{"literal prefix", raw, "[v1].=" + digest, testKey, "sha256", "[v1].=", "sha256", true},
		{"explicit sha1", raw, "sha1=" + legacy, testKey, "sha1", "sha1=", "sha1", true},
		{"empty bytes", "", testSignature(""), testKey, "", "", "sha256", true},
		{"invalid JSON", "{", testSignature("{"), testKey, "", "", "sha256", true},
		{"at byte limit", limit, testSignature(limit), testKey, "", "", "sha256", true},
		{"removed final newline", strings.TrimSuffix(raw, "\n"), digest, testKey, "", "", "sha256", false},
		{"wrong key", raw, legacy, "wrong", "sha1", "", "sha1", false},
		{"over byte limit", over, testSignature(over), testKey, "", "", "", false},
		{"missing key", raw, digest, "", "", "", "", false},
		{"unknown algorithm", raw, digest, testKey, "sha512", "", "", false},
		{"no prefix by default", raw, "sha256=" + digest, testKey, "", "", "", false},
		{"no algorithm inference", raw, "sha1=" + legacy, testKey, "", "sha1=", "", false},
		{"wrong prefix", raw, "sha256=" + digest, testKey, "", "sha512=", "", false},
		{"missing prefix", raw, digest, testKey, "", "sha256=", "", false},
		{"invalid hex", raw, "signature-marker" + digest[16:], testKey, "", "", "", false},
		{"short digest", raw, digest[:62], testKey, "", "", "", false},
		{"long digest", raw, legacy + "00", testKey, "sha1", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid, algorithm, err := verifySignedPayload(tc.payload, tc.signature, tc.key, tc.algorithm, tc.prefix)
			if tc.wantAlgorithm == "" {
				requirePrivateError(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.valid, valid)
			assert.Equal(t, tc.wantAlgorithm, algorithm)
		})
	}
}

func TestGitHubEventHeaders(t *testing.T) {
	const event = "X-GitHub-Event"
	delivery := "header-marker-id"
	for _, tc := range []struct {
		name, provider string
		headers        map[string]any
		wantEvent      string
		wantDelivery   *string
	}{
		{"mixed case", "github", map[string]any{"x-GITHUB-event": "push", "X-github-DELIVERY": delivery}, "push", &delivery},
		{"absent delivery", "github", map[string]any{event: "issues"}, "issues", nil},
		{"unsupported provider", "gitlab", map[string]any{event: "header-marker"}, "", nil},
		{"missing event", "github", map[string]any{"X-GitHub-Delivery": delivery}, "", nil},
		{"blank event", "github", map[string]any{event: " \t"}, "", nil},
		{"collision", "github", map[string]any{event: "push", "x-github-event": "header-marker"}, "", nil},
		{"other collision", "github", map[string]any{event: "push", "Other": "a", "OTHER": "b"}, "", nil},
		{"non-string event", "github", map[string]any{event: []string{"header-marker"}}, "", nil},
		{"non-string delivery", "github", map[string]any{event: "push", "X-GitHub-Delivery": 42}, "", nil},
		{"non-string unrelated header", "github", map[string]any{event: "push", "header-marker": false}, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, id, err := githubEventHeaders(tc.provider, tc.headers)
			if tc.wantEvent == "" {
				requirePrivateError(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantEvent, got)
			assert.Equal(t, tc.wantDelivery, id)
		})
	}
}

func benchmarkWebhookSizes(b *testing.B, run func(*testing.B, int)) {
	b.Helper()
	b.Run("1KiB", func(b *testing.B) { run(b, 1024) })
	b.Run("1MiB", func(b *testing.B) { run(b, webhookLimit) })
}

func BenchmarkVerifySignedPayload(b *testing.B) {
	benchmarkWebhookSizes(b, func(b *testing.B, size int) {
		payload := strings.Repeat("x", size)
		signature := testSignature(payload)
		b.ReportAllocs()
		b.SetBytes(int64(len(payload)))
		for b.Loop() {
			valid, algorithm, err := verifySignedPayload(payload, signature, testKey, "sha256", "")
			if err != nil || !valid || algorithm != "sha256" {
				b.Fatalf("verification returned %v, %q, %v", valid, algorithm, err)
			}
		}
	})
}
