package webhook

import (
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"
)

func parseWebhookBody(payload, contentType string) (body any, mediaType string, err error) {
	if sizeErr := checkPayloadSize(payload); sizeErr != nil {
		return nil, "", sizeErr
	}
	if contentType == "" {
		contentType = "application/json"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", errors.New("invalid webhook content type")
	}
	if charset, ok := params["charset"]; ok && !strings.EqualFold(charset, "utf-8") {
		return nil, "", errors.New("unsupported webhook charset")
	}
	if !utf8.ValidString(payload) {
		return nil, "", errors.New("invalid UTF-8 webhook payload")
	}

	switch mediaType {
	case "application/json":
		if err = json.Unmarshal([]byte(payload), &body); err != nil {
			return nil, "", errors.New("invalid webhook JSON")
		}
	case "application/x-www-form-urlencoded":
		form, parseErr := url.ParseQuery(payload)
		if parseErr != nil || !validFormUTF8(form) {
			return nil, "", errors.New("invalid webhook form")
		}
		body = form
	default:
		return nil, "", errors.New("unsupported webhook content type")
	}
	return body, mediaType, nil
}

// Percent decoding can introduce invalid bytes even in an ASCII payload.
func validFormUTF8(form url.Values) bool {
	for key, values := range form {
		if !utf8.ValidString(key) {
			return false
		}
		for _, value := range values {
			if !utf8.ValidString(value) {
				return false
			}
		}
	}
	return true
}
