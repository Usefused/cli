package configfile

import (
	"testing"
)

// TestValidateAppAuthManagedReferences proves Capability App auth validation admits valid managed refs and rejects arbitrary secret namespaces.
func TestValidateAppAuthManagedReferences(t *testing.T) {
	cases := []struct {
		name, authType, authName, ref string
		valid                         bool
	}{
		{"oauth", "oauth", "oauth2", "${fused.bucket.auth.slack.oauth2}", true},
		{"oidc", "oidc", "login", "${fused.bucket.auth.login.login}", true},
		{"local bucket", "oauth", "confluenceOAuth", "${bucket.auth.jira.jiraOAuth}", true},
		{"api key", "api_key", "oauth2", "${fused.bucket.auth.slack.oauth2}", false},
		{"missing target", "oauth", "", "${fused.bucket.auth.slack.oauth2}", false},
		{"padded target", "oauth", " target ", "${bucket.auth.jira.source}", false},
		{"private secret", "oauth", "oauth2", "${fused.bucket.secret.api_key}", false},
		{"extra segment", "oauth", "oauth2", "${fused.bucket.auth.slack.oauth2.secret}", false},
		{"missing scheme", "oauth", "oauth2", "${fused.bucket.auth.slack}", false},
		{"surrounding text", "oauth", "oauth2", "prefix ${fused.bucket.auth.slack.oauth2}", false},
		{"trailing expression", "oauth", "oauth2", "${fused.bucket.auth.slack.oauth2}${other}", false},
	}
	for _, tc := range cases {
		// Validate every managed and bucket auth reference through the production validator.
		t.Run(tc.name, func(t *testing.T) {
			err := validateAppAuth("slack", &AppAuth{Type: tc.authType, Name: tc.authName, Ref: tc.ref}, KindUnifiedApp)
			// Invalid namespaces and selectors must fail locally rather than becoming broker requests.
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid managed reference admitted")
				}
				return
			}
			// Valid managed references must pass validation cleanly.
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
