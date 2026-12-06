package domain

import "testing"

func TestLoginRedirectDoesNotFalsePositiveOnJSONBody(t *testing.T) {
	jsonBody := `[[13, "Model wrote about https://accounts.google.com/ServiceLogin in its explanation"]]`
	if IsLoginRedirectPayload(jsonBody) {
		t.Fatalf("JSON body mentioning accounts.google.com should not be classified as login redirect")
	}
	err := ClassifyError(500, jsonBody, "application/json")
	if err.Kind == KindSessionExpired {
		t.Fatalf("JSON error mentioning accounts.google.com misclassified as KindSessionExpired: %+v", err)
	}

	htmlBody := `<!DOCTYPE html><html><head><title>Sign in</title></head><body><form action="https://accounts.google.com/ServiceLogin"></form></body></html>`
	if !IsLoginRedirectPayload(htmlBody) {
		t.Fatalf("HTML login page should be classified as login redirect")
	}
	htmlErr := ClassifyError(200, htmlBody, "text/html; charset=utf-8")
	if htmlErr.Kind != KindSessionExpired {
		t.Fatalf("HTML login redirect classified as %v, want KindSessionExpired", htmlErr.Kind)
	}
}
