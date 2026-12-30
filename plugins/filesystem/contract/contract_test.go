package contract

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type payload = map[string]any

const largestSafe = 1<<53 - 1

func checkRoute(t *testing.T, defaults Defaults, verb string, inputs payload, target string, want payload) {
	t.Helper()
	before := maps.Clone(inputs)
	got, err := Normalize("filesystem."+verb, inputs, defaults)
	require.NoError(t, err)
	assert.Equal(t, target, got.QualifiedOperation)
	if !assert.Equal(t, want, got.Inputs) {
		return
	}
	got.Inputs["probe"] = true
	assert.Equal(t, before, inputs)
}

func TestFilesystemResolvesLocations(t *testing.T) {
	const root = "/srv/reports"
	local := Defaults{"local", root}
	remote := Defaults{"s3", root}
	for _, tc := range []struct {
		name     string
		defaults Defaults
		verb     string
		in       payload
		target   string
		want     payload
	}{
		{"relative", local, "delete", payload{"path": "daily/a"}, "filesystem-local.delete", payload{"path": root + "/daily/a"}},
		{"absolute", local, "read", payload{"path": root + "/a"}, "filesystem-local.read", payload{"path": root + "/a"}},
		{"unrestricted absolute", Defaults{Backend: "local"}, "read", payload{"path": "/other/a"}, "filesystem-local.read", payload{"path": "/other/a"}},
		{"clean relative", Defaults{Backend: "local"}, "read", payload{"path": "./daily//a"}, "filesystem-local.read", payload{"path": "daily/a"}},
		{"literal escapes", local, "read", payload{"path": "a%20b"}, "filesystem-local.read", payload{"path": root + "/a%20b"}},
		{"override", local, "read", payload{"backend": "azure", "path": "logs/a//./b"}, "filesystem-azure.read", payload{"path": "logs/a//./b"}},
		{"cloud default", remote, "read", payload{"path": "logs/a%2Fb"}, "filesystem-s3.read", payload{"path": "logs/a%2Fb"}},
		{"file", remote, "read", payload{"uri": "file:///srv/reports/a%20b"}, "filesystem-local.read", payload{"uri": "file:///srv/reports/a%20b"}},
		{"decode once", remote, "read", payload{"uri": "file:///srv/reports/%252e%252e/a"}, "filesystem-local.read", payload{"uri": "file:///srv/reports/%252e%252e/a"}},
		{"s3", local, "read", payload{"uri": "s3://logs/a//b"}, "filesystem-s3.read", payload{"uri": "s3://logs/a//b"}},
		{"matching backend", local, "read", payload{"backend": "gcs", "uri": "gs://logs/a"}, "filesystem-gcs.read", payload{"uri": "gs://logs/a"}},
		{"gs", local, "read", payload{"uri": "gs://logs/a%2Fb"}, "filesystem-gcs.read", payload{"uri": "gs://logs/a%2Fb"}},
		{"azblob", local, "read", payload{"uri": "azblob://logs/a"}, "filesystem-azure.read", payload{"uri": "azblob://logs/a"}},
		{"bucket uri", local, "list", payload{"uri": "gs://logs"}, "filesystem-gcs.list", payload{"uri": "gs://logs"}},
		{"bucket path", remote, "list", payload{"path": "logs"}, "filesystem-s3.list", payload{"path": "logs"}},
		{"destination route", local, "copy", payload{"source_uri": "s3://logs/a", "destination_uri": "gs://archive/a"}, "filesystem-gcs.copy", payload{"source_uri": "s3://logs/a", "destination_uri": "gs://archive/a"}},
		{"local source", remote, "copy", payload{"source_uri": "file:///srv/reports/a b", "destination_uri": "gs://archive/a"}, "filesystem-gcs.copy", payload{"source_uri": "file:///srv/reports/a%20b", "destination_uri": "gs://archive/a"}},
		{"local destination", remote, "copy", payload{"source_uri": "gs://logs/a", "destination_uri": "file:///srv/reports/a b"}, "filesystem-local.copy", payload{"source_uri": "gs://logs/a", "destination_uri": "file:///srv/reports/a%20b"}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkRoute(t, tc.defaults, tc.verb, tc.in, tc.target, tc.want) })
	}
	for _, uri := range []string{"ftp://logs/a", "gs://logs/%zz", "s3://user@logs/a", "gs://logs/a?q=x", "azblob://logs/a#x", "file://remote/srv/reports/a", "file:relative", "gs:///a", "s3://logs", "gs://logs/", "file:///srv/reports/%2e%2e/a", "file:///srv/reports/a%00b", "file:///srv/reports-old/a"} {
		t.Run("reject URI "+uri, func(t *testing.T) {
			_, err := Normalize("filesystem.read", payload{"uri": uri}, local)
			require.Error(t, err)
		})
	}
	for _, tc := range []struct {
		name     string
		defaults Defaults
		verb     string
		in       payload
	}{
		{"conflict", local, "read", payload{"backend": "azure", "uri": "gs://logs/a"}},
		{"unknown backend", local, "read", payload{"backend": "ftp", "path": "logs/a"}},
		{"relative root", Defaults{"local", "reports"}, "read", payload{"path": "a"}},
		{"missing bucket", remote, "read", payload{"path": "/a"}},
		{"missing key", remote, "read", payload{"path": "logs"}},
		{"scheme in cloud path", remote, "read", payload{"path": "s3://logs/a"}},
		{"sibling", local, "read", payload{"path": "/srv/reports-old/a"}},
		{"traversal", local, "read", payload{"path": "daily/../a"}},
		{"nul", local, "read", payload{"path": "a\x00b"}},
		{"outside source", local, "copy", payload{"source_uri": "file:///outside", "destination_uri": "gs://logs/a"}},
		{"outside destination", local, "copy", payload{"source_uri": "gs://logs/a", "destination_uri": "file:///srv/reports/%2e%2e/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Normalize("filesystem."+tc.verb, tc.in, tc.defaults)
			require.Error(t, err)
		})
	}
}

func TestFilesystemValidatesRequests(t *testing.T) {
	for _, backend := range []string{"local", "s3", "gcs", "azure"} {
		t.Run("defaults "+backend, func(t *testing.T) {
			got, err := ParseDefaults(payload{"backend": backend})
			require.NoError(t, err)
			assert.Equal(t, Defaults{Backend: backend}, got)
			got, err = ParseDefaults(payload{"backend": backend, "root": "/srv/reports"})
			require.NoError(t, err)
			assert.Equal(t, Defaults{backend, "/srv/reports"}, got)
		})
	}
	for _, cfg := range []payload{{}, {"backend": " "}, {"backend": "ftp"}, {"backend": 1}, {"backend": "local", "root": " "}, {"backend": "local", "root": false}, {"backend": "local", "root": "relative"}} {
		_, err := ParseDefaults(cfg)
		assert.Error(t, err, "%v", cfg)
	}
	t.Run("ordered fresh descriptors", func(t *testing.T) {
		locator := []Input{{"backend", "string", false}, {"uri", "string", false}, {"path", "string", false}}
		want := []Contract{
			{"write", slices.Concat(locator, []Input{{"content", "string", false}, {"source", "string", false}, {"content_type", "string", false}, {"metadata", "object", false}}), []Input{{"uri", "string", true}, {"size", "integer", true}, {"etag", "string", false}}},
			{"read", slices.Concat(locator, []Input{{"destination", "string", false}, {"max_bytes", "integer", false}}), []Input{{"size", "integer", true}, {"content", "string", false}, {"path", "string", false}}},
			{"delete", locator, []Input{{"ok", "boolean", true}}},
			{"list", slices.Concat(locator, []Input{{"prefix", "string", false}, {"max_keys", "integer", false}}), []Input{{"entries", "array", true}}},
			{"presign", slices.Concat(locator, []Input{{"expires", "integer", false}}), []Input{{"url", "string", true}, {"expires_at", "string", true}}},
			{"copy", []Input{{"source_uri", "string", true}, {"destination_uri", "string", true}, {"metadata", "object", false}}, []Input{{"ok", "boolean", true}, {"destination_uri", "string", true}}},
		}
		got := Contracts()
		require.Equal(t, want, got)
		got[0].Name = "changed"
		got[0].Inputs[0].Name = "changed"
		got[0].Outputs[0].Name = "changed"
		assert.Equal(t, want, Contracts())
	})
	defaults := Defaults{"s3", "/srv/reports"}
	metadata := func() payload { return payload{"labels": payload{"team": "reports"}} }
	for _, tc := range []struct {
		verb                    string
		minimal, optional, want payload
	}{
		{"write", payload{"path": "logs/a", "content": ""}, payload{"path": "logs/a", "source": "a", "content_type": "text/plain", "metadata": metadata()}, payload{"path": "logs/a", "source": "/srv/reports/a", "content_type": "text/plain", "metadata": metadata()}},
		{"read", payload{"path": "logs/a"}, payload{"path": "logs/a", "destination": "a", "max_bytes": 1}, payload{"path": "logs/a", "destination": "/srv/reports/a", "max_bytes": 1}},
		{"delete", payload{"path": "logs/a"}, payload{"backend": "s3", "uri": "s3://logs/a"}, payload{"uri": "s3://logs/a"}},
		{"list", payload{"path": "logs"}, payload{"path": "logs", "prefix": "daily", "max_keys": 2}, payload{"path": "logs", "prefix": "daily", "max_keys": 2}},
		{"presign", payload{"path": "logs/a"}, payload{"path": "logs/a", "expires": 60}, payload{"path": "logs/a", "expires": 60}},
		{"copy", payload{"source_uri": "gs://logs/a", "destination_uri": "s3://archive/a"}, payload{"source_uri": "gs://logs/a", "destination_uri": "s3://archive/a", "metadata": metadata()}, payload{"source_uri": "gs://logs/a", "destination_uri": "s3://archive/a", "metadata": metadata()}},
	} {
		t.Run(tc.verb+" minimal", func(t *testing.T) {
			checkRoute(t, defaults, tc.verb, tc.minimal, "filesystem-s3."+tc.verb, maps.Clone(tc.minimal))
		})
		t.Run(tc.verb+" optional", func(t *testing.T) {
			checkRoute(t, defaults, tc.verb, tc.optional, "filesystem-s3."+tc.verb, tc.want)
			if _, ok := tc.optional["metadata"]; ok {
				assert.Equal(t, metadata(), tc.optional["metadata"])
			}
		})
	}
	for _, tc := range []struct {
		name, op string
		in       payload
	}{
		{"unknown", "filesystem.move", payload{"path": "logs/a"}},
		{"unqualified", "read", payload{"path": "logs/a"}},
		{"missing", "filesystem.read", payload{}},
		{"competing", "filesystem.read", payload{"path": "logs/a", "uri": "s3://logs/a"}},
		{"blank uri", "filesystem.read", payload{"uri": " "}},
		{"blank path", "filesystem.read", payload{"path": " "}},
		{"path type", "filesystem.read", payload{"path": 1}},
		{"uri type", "filesystem.read", payload{"uri": false}},
		{"backend type", "filesystem.read", payload{"backend": 1, "path": "logs/a"}},
		{"both", "filesystem.write", payload{"path": "logs/a", "content": "", "source": "a"}},
		{"neither", "filesystem.write", payload{"path": "logs/a"}},
		{"blank source", "filesystem.write", payload{"path": "logs/a", "source": " "}},
		{"outside upload", "filesystem.write", payload{"uri": "gs://logs/a", "source": "/srv/reports-old/a"}},
		{"outside download", "filesystem.read", payload{"uri": "gs://logs/a", "destination": "../a"}},
		{"blank destination", "filesystem.read", payload{"path": "logs/a", "destination": " "}},
		{"content type", "filesystem.write", payload{"path": "logs/a", "content": 1}},
		{"metadata type", "filesystem.write", payload{"path": "logs/a", "content": "", "metadata": "bad"}},
		{"null", "filesystem.list", payload{"path": "logs", "prefix": nil}},
		{"unexpected", "filesystem.delete", payload{"path": "logs/a", "root": "/"}},
		{"missing source", "filesystem.copy", payload{"destination_uri": "gs://logs/a"}},
		{"missing destination", "filesystem.copy", payload{"source_uri": "gs://logs/a"}},
		{"copy override", "filesystem.copy", payload{"source_uri": "gs://logs/a", "destination_uri": "s3://logs/a", "backend": "s3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Normalize(tc.op, tc.in, defaults)
			require.Error(t, err)
		})
	}
	for verb, field := range map[string]string{"list": "max_keys", "read": "max_bytes", "presign": "expires"} {
		t.Run(field, func(t *testing.T) {
			for _, n := range []any{1, uint64(largestSafe), int64(largestSafe), float64(1), float64(largestSafe)} {
				in := payload{"path": "logs/a", field: n}
				checkRoute(t, defaults, verb, in, "filesystem-s3."+verb, maps.Clone(in))
			}
			for _, n := range invalidNumbers() {
				_, err := Normalize("filesystem."+verb, payload{"path": "logs/a", field: n}, defaults)
				assert.Error(t, err, "%T %v", n, n)
			}
			_, err := Normalize("filesystem."+verb, payload{"path": "logs/a", field: 0}, defaults)
			require.Error(t, err)
		})
	}
}

func invalidNumbers() []any {
	return []any{uint64(largestSafe + 1), -1, -1.0, 1.5, int64(largestSafe + 1), float64(largestSafe + 1), math.NaN(), math.Inf(1), "1", nil}
}

func TestFilesystemProjectsResults(t *testing.T) {
	request := func(verb string) NormalizedRequest {
		in := payload{"uri": "s3://logs/a"}
		if verb == "copy" {
			in = payload{"source_uri": "gs://logs/a", "destination_uri": "s3://logs/a"}
		}
		return NormalizedRequest{"filesystem-s3." + verb, in}
	}
	inline := request("read")
	inline.Inputs["max_bytes"] = 1
	download := request("read")
	download.Inputs["destination"] = "/tmp/a"
	list := request("list")
	list.Inputs["max_keys"] = 2
	entry := payload{"uri": "s3://logs/a", "size": 0.0, "etag": "tag", "metadata": payload{"private": "marker"}}
	for _, tc := range []struct {
		name string
		req  NormalizedRequest
		want payload
	}{
		{"write", request("write"), payload{"uri": "s3://logs/a", "size": 0}},
		{"etag", request("write"), payload{"uri": "s3://logs/a", "size": float64(largestSafe), "etag": "tag"}},
		{"inline", inline, payload{"size": 0.0, "content": ""}},
		{"download", download, payload{"size": int64(largestSafe), "path": "/tmp/a"}},
		{"delete", request("delete"), payload{"ok": false}},
		{"empty list", list, payload{"entries": []any{}}},
		{"filtered list", list, payload{"entries": []any{payload{"uri": "s3://logs/a", "size": 0.0, "etag": "tag"}, payload{"uri": "s3://logs/b"}}}},
		{"presign", request("presign"), payload{"url": "https://logs/a", "expires_at": "2030-01-01T00:00:00Z"}},
		{"copy", request("copy"), payload{"ok": true, "destination_uri": "s3://logs/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := maps.Clone(tc.want)
			data["private"] = "marker"
			if tc.name == "filtered list" {
				data["entries"] = []any{entry, payload{"uri": "s3://logs/b"}}
			}
			got, err := ProjectResult(tc.req, data)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			if tc.name == "filtered list" {
				assert.Equal(t, payload{"private": "marker"}, entry["metadata"])
				entry["uri"] = "changed"
				assert.Equal(t, tc.want, got)
			}
		})
	}
	for _, tc := range []struct {
		name string
		req  NormalizedRequest
		data payload
	}{
		{"unknown target", NormalizedRequest{QualifiedOperation: "other.read"}, payload{"size": 1, "content": "a"}},
		{"unknown verb", request("move"), payload{"ok": true}},
		{"missing uri", request("write"), payload{"size": 0}},
		{"relative uri", request("write"), payload{"uri": "rapport", "size": 5}},
		{"missing object key", request("write"), payload{"uri": "s3://logs", "size": 5}},
		{"unsupported destination", request("copy"), payload{"ok": true, "destination_uri": "https://logs/a"}},
		{"invalid entry URI", list, payload{"entries": []any{payload{"uri": "file://remote/a"}}}},
		{"blank uri", request("write"), payload{"uri": " ", "size": 0}},
		{"missing size", request("write"), payload{"uri": "s3://logs/a"}},
		{"bad etag", request("write"), payload{"uri": "s3://logs/a", "size": 0, "etag": nil}},
		{"inline path", inline, payload{"size": 1, "path": "/tmp/a"}},
		{"download content", download, payload{"size": 1, "content": "a"}},
		{"inline dual", inline, payload{"size": 1, "content": "a", "path": "/tmp/a"}},
		{"download dual", download, payload{"size": 1, "content": "a", "path": "/tmp/a"}},
		{"inline neither", inline, payload{"size": 0}},
		{"download neither", download, payload{"size": 0}},
		{"missing read size", inline, payload{"content": "a"}},
		{"bad content", inline, payload{"size": 0, "content": false}},
		{"blank path", download, payload{"size": 0, "path": " "}},
		{"missing ok", request("delete"), payload{}},
		{"bad ok", request("delete"), payload{"ok": "true"}},
		{"missing entries", list, payload{}},
		{"null entries", list, payload{"entries": nil}},
		{"object entries", list, payload{"entries": payload{}}},
		{"oversized inline", inline, payload{"size": 2, "content": "ab"}},
		{"too many entries", list, payload{"entries": []any{entry, entry, entry}}},
		{"URL with credentials", request("presign"), payload{"url": "https://user@logs/a", "expires_at": "2030-01-01T00:00:00Z"}},
		{"missing url", request("presign"), payload{"expires_at": "later"}},
		{"missing expiry", request("presign"), payload{"url": "https://logs/a"}},
		{"blank url", request("presign"), payload{"url": " ", "expires_at": "later"}},
		{"blank expiry", request("presign"), payload{"url": "https://logs/a", "expires_at": " "}},
		{"missing destination", request("copy"), payload{"ok": true}},
		{"blank destination", request("copy"), payload{"ok": true, "destination_uri": " "}},
		{"missing copy ok", request("copy"), payload{"destination_uri": "s3://logs/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ProjectResult(tc.req, tc.data)
			require.Error(t, err)
		})
	}
	for _, bad := range []any{nil, "item", payload{}, payload{"uri": " "}, payload{"uri": 3}, payload{"uri": "s3://logs/a", "etag": false}, payload{"uri": "s3://logs/a", "size": nil}} {
		t.Run(fmt.Sprintf("invalid entry %v", bad), func(t *testing.T) {
			_, err := ProjectResult(list, payload{"entries": []any{payload{"uri": "s3://logs/b"}, bad}})
			require.Error(t, err)
		})
	}
	for _, n := range invalidNumbers() {
		t.Run(fmt.Sprintf("invalid size %T %v", n, n), func(t *testing.T) {
			_, err := ProjectResult(inline, payload{"size": n, "content": ""})
			assert.Error(t, err)
			_, err = ProjectResult(list, payload{"entries": []any{payload{"uri": "s3://logs/a", "size": n}}})
			assert.Error(t, err)
		})
	}
}
