package web

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
)

func TestReadSanitizedJSON_RedactsNestedSecrets(t *testing.T) {
	t.Parallel()

	body := `{"query":"mutation { updatePassword(input:{oldPassword: \"hunter2\", newPassword:\"s3cret\"}) { __typename } createAPIToken(input:{password:\"pw\"}) { __typename } }",` +
		`"variables":{"input":{"oldPassword":"OLDPW","newPassword":"NEWPW","list":[{"apiKey":"AK"},{"name":"keep"}]}},` +
		`"token":"TOP","name":"visible"}`
	got, err := readSanitizedJSON(bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"hunter2", "s3cret", `\"pw\"`, "OLDPW", "NEWPW", `"AK"`, "TOP"} {
		if strings.Contains(got, secret) {
			t.Errorf("sanitized body leaks %q: %s", secret, got)
		}
	}
	for _, keep := range []string{"visible", "keep", "updatePassword"} {
		if !strings.Contains(got, keep) {
			t.Errorf("sanitized body dropped %q: %s", keep, got)
		}
	}
}

func TestRedactQuery(t *testing.T) {
	t.Parallel()

	got := redact(url.Values{"api_key": {"K"}, "x": {"1"}})
	if strings.Contains(got, "K&") || strings.Contains(got, "=K") || !strings.Contains(got, "x=1") {
		t.Errorf("unexpected redact output %q", got)
	}
}
