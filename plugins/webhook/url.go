package webhook

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func buildWorkflowRunURL(baseURL, scope, workflow string) (runURL string, err error) {
	if !validWebhookURL(baseURL, false) {
		return runURL, errors.New("invalid webhook base URL")
	}
	if !safeSegment(scope) || !safeSegment(workflow) {
		return runURL, errors.New("invalid workflow scope or name")
	}
	return strings.TrimSuffix(baseURL, "/") + "/api/workflows/" + url.PathEscape(scope) + "/" + url.PathEscape(workflow) + "/run", nil
}

func validWebhookURL(raw string, httpsOnly bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, " ?#") {
		return false
	}
	if u.Scheme != "https" && (httpsOnly || u.Scheme != "http") {
		return false
	}
	if port := u.Port(); port != "" {
		number, parseErr := strconv.ParseUint(port, 10, 16)
		if parseErr != nil || number == 0 {
			return false
		}
	}
	path := strings.TrimPrefix(u.EscapedPath(), "/")
	if path == "" {
		return true
	}
	for segment := range strings.SplitSeq(strings.TrimSuffix(path, "/"), "/") {
		if !safeSegment(segment) {
			return false
		}
	}
	return true
}

// Check each decoding layer because a reverse proxy may unescape before routing.
func safeSegment(segment string) bool {
	for {
		if strings.TrimSpace(segment) == "" || segment == "." || segment == ".." ||
			strings.ContainsAny(segment, "/\\") || strings.ContainsFunc(segment, unicode.IsControl) || !utf8.ValidString(segment) {
			return false
		}
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return false
		}
		if decoded == segment {
			return true
		}
		segment = decoded
	}
}
