package webhook

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	jsonMedia = "application/json"
	formMedia = "application/x-www-form-urlencoded"
)

func TestParseWebhookBody(t *testing.T) {
	value := strings.Repeat("é", (webhookLimit-2)/2)
	quoted := "\"" + value + "\""
	for _, tc := range []struct {
		name, payload, contentType, wantMedia string
		want                                  any
	}{
		{"nested default JSON", `{"event":{"items":[true,null,"x"]}}`, "", jsonMedia, map[string]any{"event": map[string]any{"items": []any{true, nil, "x"}}}},
		{"normalized array", "[false] \n", "Application/JSON; Charset=\"UTF-8\"", jsonMedia, []any{false}},
		{"scalar", "true", "", jsonMedia, true},
		{"null", "null", "", jsonMedia, nil},
		{"ordered form", "a+b=one%26two&a+b=&a+b=last&only=%2B%3D", "Application/X-Www-Form-Urlencoded; charset=utf-8", formMedia, map[string][]string{"a b": {"one&two", "", "last"}, "only": {"+="}}},
		{"JSON at limit", quoted, "", jsonMedia, value},
		{"JSON over limit", quoted + " ", "", "", nil},
		{"form at limit", "x=" + value, formMedia, formMedia, map[string][]string{"x": {value}}},
		{"form over limit", "x=" + value + "!", formMedia, "", nil},
		{"unsupported media", "{}", "text/plain", "", nil},
		{"unsupported charset", "{}", "application/json; charset=utf-16", "", nil},
		{"malformed JSON", `{"payload-marker":`, "", "", nil},
		{"second JSON value", `{} "payload-marker"`, "", "", nil},
		{"trailing garbage", "{} payload-marker", "", "", nil},
		{"partial form", "ok=payload-marker&bad=%ZZ", formMedia, "", nil},
		{"invalid UTF-8 form key", "ok=payload-marker&%FF=x", formMedia, "", nil},
		{"invalid UTF-8 repeated form value", "ok=payload-marker&ok=%FF", formMedia + "; charset=UTF-8", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, media, err := parseWebhookBody(tc.payload, tc.contentType)
			if tc.wantMedia == "" {
				requirePrivateError(t, err)
				assert.Nil(t, body)
				assert.Empty(t, media)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantMedia, media)
			if values, ok := body.(url.Values); ok {
				body = map[string][]string(values)
			}
			if fields, ok := body.(map[string]any); ok && media == formMedia {
				want := tc.want.(map[string][]string)
				require.Len(t, fields, len(want))
				for key, list := range want {
					assert.Equal(t, list, fields[key])
				}
				return
			}
			if !reflect.DeepEqual(tc.want, body) {
				t.Errorf("unexpected decoded %T for %d bytes", body, len(tc.payload))
			}
		})
	}
}

func BenchmarkParseWebhookBody(b *testing.B) {
	for _, tc := range []struct{ name, media string }{
		{"JSON", jsonMedia}, {"form", formMedia},
	} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkWebhookSizes(b, func(b *testing.B, size int) {
				value := strings.Repeat("x", size-2)
				payload := "\"" + value + "\""
				if tc.media == formMedia {
					payload = "x=" + value
				}
				b.ReportAllocs()
				b.SetBytes(int64(len(payload)))
				var body any
				for b.Loop() {
					var media string
					var err error
					body, media, err = parseWebhookBody(payload, tc.media)
					if err != nil || media != tc.media || body == nil {
						b.Fatalf("parse returned %T, %q, %v", body, media, err)
					}
				}
				if tc.media == jsonMedia {
					require.Equal(b, value, body)
					return
				}
				encoded, err := json.Marshal(body)
				require.NoError(b, err)
				require.JSONEq(b, `{"x":["`+value+`"]}`, string(encoded))
			})
		})
	}
}
