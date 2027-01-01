package webhook

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // Explicit legacy webhook HMAC compatibility.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

func checkPayloadSize(payload string) error {
	if len(payload) > 1<<20 {
		return errors.New("webhook payload exceeds 1 MiB")
	}
	return nil
}

func verifySignedPayload(payload, signature, secret, algorithm, prefix string) (valid bool, selectedAlgorithm string, err error) {
	if sizeErr := checkPayloadSize(payload); sizeErr != nil {
		return false, "", sizeErr
	}
	if secret == "" {
		return false, "", errors.New("webhook secret is required")
	}

	newHash := sha256.New
	switch algorithm {
	case "", "sha256":
		algorithm = "sha256"
	case "sha1":
		newHash = sha1.New
	default:
		return false, "", errors.New("unsupported webhook signature algorithm")
	}

	digest, ok := strings.CutPrefix(signature, prefix)
	if !ok || len(digest) != hex.EncodedLen(newHash().Size()) {
		return false, "", errors.New("invalid webhook signature format")
	}
	expected, err := hex.DecodeString(digest)
	if err != nil {
		return false, "", errors.New("invalid webhook signature encoding")
	}
	mac := hmac.New(newHash, []byte(secret))
	mac.Write([]byte(payload))
	return hmac.Equal(mac.Sum(nil), expected), algorithm, nil
}

func githubEventHeaders(provider string, headers map[string]any) (eventType string, deliveryID *string, err error) {
	if provider != "github" {
		return eventType, nil, errors.New("unsupported webhook provider")
	}
	folded := make(map[string]string, len(headers))
	for name, raw := range headers {
		key := strings.ToLower(name)
		if _, exists := folded[key]; exists {
			return eventType, nil, errors.New("duplicate webhook header")
		}
		value, ok := raw.(string)
		if !ok {
			return eventType, nil, errors.New("webhook headers must be strings")
		}
		folded[key] = value
	}

	event := folded["x-github-event"]
	if strings.TrimSpace(event) == "" {
		return eventType, nil, errors.New("GitHub event header is required")
	}
	if id, ok := folded["x-github-delivery"]; ok {
		deliveryID = &id
	}
	return event, deliveryID, nil
}
