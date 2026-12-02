package signaturepolicy_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Usefused/cli/internal/signaturepolicy"
	"gopkg.in/yaml.v3"
)

// TestStructuredSignatureFixturesJSONAndYAMLRoundTrip protects the distinct
// raw-body, form, and conditional verification recipes across config formats.
func TestStructuredSignatureFixturesJSONAndYAMLRoundTrip(t *testing.T) {
	fixtures, err := filepath.Glob(filepath.Join("..", "..", "..", "contract-fixtures", "signature", "v1_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Canonical fixtures are named explicitly so losing coverage fails loudly,
	// while newly added v1 fixtures automatically join the round-trip matrix.
	required := map[string]bool{
		"v1_generic_header.json":              false,
		"v1_conditional_challenge_jwt.json":   false,
		"v1_raw_body_callback_signature.json": false,
		"v1_url_form_signature.json":          false,
	}
	for _, fixture := range fixtures {
		name := filepath.Base(fixture)
		if _, ok := required[name]; ok {
			required[name] = true
		}
		t.Run(name, func(t *testing.T) {
			payload, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatal(err)
			}
			var config signaturepolicy.Config
			if err := json.Unmarshal(payload, &config); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			assertSemanticJSON(t, encoded, payload)
			assertYAMLRoundTrip(t, config)
		})
	}
	for name, found := range required {
		if !found {
			t.Errorf("required signature fixture %q is missing", name)
		}
	}
}

func assertYAMLRoundTrip(t *testing.T, config signaturepolicy.Config) {
	t.Helper()
	yamlPayload, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	var fromYAML signaturepolicy.Config
	if err := yaml.Unmarshal(yamlPayload, &fromYAML); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromYAML, config) {
		t.Fatalf("YAML transport changed signature policy:\n%s", yamlPayload)
	}
}

func TestStructuredSignatureRejectsUnknownOrTrailingJSON(t *testing.T) {
	for _, payload := range []string{
		`{"version":1,"rules":[],"signing_secret":"literal"}`,
		`{"version":1,"rules":[]} {}`,
	} {
		var config signaturepolicy.Config
		if err := json.Unmarshal([]byte(payload), &config); err == nil {
			t.Fatalf("accepted non-canonical signature policy: %s", payload)
		}
	}
}

func assertSemanticJSON(t *testing.T, gotPayload, wantPayload []byte) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(gotPayload, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wantPayload, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("signature transport changed JSON\ngot:  %s\nwant: %s", gotPayload, wantPayload)
	}
}

// TestAuthenticatedSignatureRoundTrip preserves v2 freshness and authenticated-response fields through both supported config formats.
func TestAuthenticatedSignatureRoundTrip(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join("..", "..", "..", "contract-fixtures", "signature", "v2_authenticated_challenge.json"))
	// This exact fixture makes loss of the new security fields visible rather than skipping an empty glob.
	if err != nil {
		t.Fatal(err)
	}
	var config signaturepolicy.Config
	// Strict decoding must admit the complete negotiated v2 contract.
	if err := json.Unmarshal(payload, &config); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(config)
	// Re-encoding must retain every signed-message and response field.
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticJSON(t, encoded, payload)
	assertYAMLRoundTrip(t, config)
}

// TestStructuredHeaderV3RoundTrip preserves v3 header field extraction, source components, and per-webhook secret refs.
func TestStructuredHeaderV3RoundTrip(t *testing.T) {
	payload := []byte(`{"version":3,"rules":[{"name":"stripe_signed_event","kind":"event","predicates":[],"verification":{"kind":"signature","signature":{"secret_ref":"${webhook.secret}","signature":{"location":"header","name":"Stripe-Signature","field":{"key":"v1","separator":",","assignment":"="}},"components":[{"kind":"source","source":{"location":"header","name":"Stripe-Signature","field":{"key":"t","separator":",","assignment":"="}},"names":[]},{"kind":"raw_body","names":[]}],"timestamp":{"source":{"location":"header","name":"Stripe-Signature","field":{"key":"t","separator":",","assignment":"="}},"max_age_ms":300000,"max_future_ms":60000},"algorithm":"hmac_sha256","encoding":"hex","comparison":"constant_time","component_separator":"."}}}]}`)
	var config signaturepolicy.Config
	// Strict decoding must admit v3 field extraction and source-backed timestamps without dropping fields.
	if err := json.Unmarshal(payload, &config); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticJSON(t, encoded, payload)
	assertYAMLRoundTrip(t, config)
}
