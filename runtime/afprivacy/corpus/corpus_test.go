package corpus_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/runtime/afprivacy"
	"github.com/omniaura/agentflow/runtime/afprivacy/corpus"
)

func TestScrubText_PlaceholderAndSynthetic(t *testing.T) {
	ctx := context.Background()
	input := "Email Alice Smith at alice.smith@acme.io or call (415) 555-8291, or DM @alicesmith_99. Alice lives at 742 Evergreen Terrace."

	t.Run("placeholder mode preserves co-reference and strips all PII", func(t *testing.T) {
		sc, err := corpus.New(corpus.Config{
			Mode:       corpus.ModePlaceholder,
			KnownNames: []string{"Alice Smith"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sc.ScrubText(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if res.Dropped {
			t.Fatalf("expected kept, got dropped (%s)", res.DropReason)
		}
		for _, leaked := range []string{"Alice", "Smith", "alice.smith@acme.io", "555-8291", "@alicesmith_99", "742 Evergreen Terrace"} {
			if strings.Contains(res.Text, leaked) {
				t.Errorf("leaked %q in scrubbed text: %s", leaked, res.Text)
			}
		}
		if !strings.Contains(res.Text, "[EMAIL_1]") || !strings.Contains(res.Text, "[PERSON_1]") || !strings.Contains(res.Text, "[PERSON_1_first]") {
			t.Errorf("expected consistent typed placeholders, got: %s", res.Text)
		}
	})

	t.Run("synthetic mode emits natural surrogates with zero raw leakage", func(t *testing.T) {
		sc, err := corpus.New(corpus.Config{
			Mode:       corpus.ModeSynthetic,
			KnownNames: []string{"Alice Smith"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sc.ScrubText(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		for _, leaked := range []string{"Alice", "Smith", "acme.io", "8291", "@alicesmith_99", "Evergreen"} {
			if strings.Contains(res.Text, leaked) {
				t.Errorf("leaked %q in synthetic text: %s", leaked, res.Text)
			}
		}
		if !strings.Contains(res.Text, "Alex Rivera") || !strings.Contains(res.Text, "Alex lives") || !strings.Contains(res.Text, "@example.com") {
			t.Errorf("expected natural consistent surrogates, got: %s", res.Text)
		}
	})
}

func TestScrubRecord_StripsIdentityAndPreservesToolJSON(t *testing.T) {
	ctx := context.Background()
	raw := `{
		"uid": "usr_real_999111222333",
		"email": "marcus@private.co",
		"display_name": "Marcus Vance",
		"prompt": "Send Marcus Vance (marcus@private.co) the notes at https://s3.example.net/doc.pdf?X-Amz-Signature=deadbeef1234567890",
		"tool_result": "{\"contact\":\"marcus@private.co\",\"wallet\":\"0x742d35Cc6634C0532925a3b844Bc454e4438f44e\",\"ok\":true}",
		"completion": "Done — emailed Marcus and kept @heydittoai in the loop."
	}`

	sc, err := corpus.New(corpus.Config{
		Mode:       corpus.ModeSynthetic,
		KnownNames: []string{"Marcus Vance"},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sc.ScrubRecord(ctx, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if res.Dropped {
		t.Fatalf("unexpected drop: %s", res.DropReason)
	}
	if res.IdentityKeysStripped != 3 {
		t.Fatalf("expected 3 stripped identity keys, got %d", res.IdentityKeysStripped)
	}

	var obj map[string]any
	if err := json.Unmarshal(res.JSON, &obj); err != nil {
		t.Fatalf("invalid scrubbed json: %v\n%s", err, res.JSON)
	}
	for _, removed := range []string{"uid", "email", "display_name"} {
		if _, exists := obj[removed]; exists {
			t.Errorf("identity key %q should have been stripped", removed)
		}
	}
	outStr := string(res.JSON)
	for _, leaked := range []string{"usr_real", "marcus@private.co", "Marcus", "Vance", "deadbeef1234567890", "0x742d35Cc6634C0532925a3b844Bc454e4438f44e"} {
		if strings.Contains(outStr, leaked) {
			t.Errorf("leaked %q in scrubbed record: %s", leaked, outStr)
		}
	}
	if !strings.Contains(outStr, "emailed Alex and kept @heydittoai") {
		t.Errorf("expected consistent first-name surrogate 'Alex' + preserved @heydittoai: %s", outStr)
	}
	// Embedded JSON string in tool_result must remain valid JSON.
	toolStr, _ := obj["tool_result"].(string)
	if !json.Valid([]byte(toolStr)) {
		t.Errorf("embedded tool_result JSON broke: %s", toolStr)
	}
}

func TestScrubRecord_DropPolicies(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		record     string
		wantReason string
	}{
		{
			name:       "api key secret",
			record:     `{"prompt":"Use key ` + "sk_" + `live_51AbCdEfGhIjKlMnOpQrStUvWxYz123456"}`,
			wantReason: "secret_or_credential",
		},
		{
			name:       "2fa otp flow",
			record:     `{"prompt":"Your verification code is 849201. Never share it."}`,
			wantReason: "secret_or_credential",
		},
		{
			name:       "ssn financial id",
			record:     `{"prompt":"My SSN is 123-45-6789 for the tax form."}`,
			wantReason: "financial_identifier",
		},
		{
			name:       "crypto seed phrase cue",
			record:     `{"prompt":"Store my 12-word seed phrase somewhere safe."}`,
			wantReason: "financial_identifier",
		},
		{
			name:       "medical record cue",
			record:     `{"prompt":"My blood test results came back and I was diagnosed with anemia."}`,
			wantReason: "medical_sensitive",
		},
		{
			name:       "clean coding prompt kept",
			record:     `{"prompt":"Summarize why blockwise FP8 helps 9B inference on a 24GB GPU.","completion":"Halves weight VRAM with minimal quality drop."}`,
			wantReason: "",
		},
	}

	sc, err := corpus.New(corpus.Config{Mode: corpus.ModePlaceholder})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sc.ScrubRecord(ctx, []byte(tc.record))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantReason == "" {
				if res.Dropped {
					t.Fatalf("expected kept, got dropped (%s)", res.DropReason)
				}
			} else {
				if !res.Dropped || res.DropReason != tc.wantReason {
					t.Fatalf("want dropped=%q, got dropped=%v reason=%q", tc.wantReason, res.Dropped, res.DropReason)
				}
			}
		})
	}
}

func TestScrubJSONL_AndAuditReportZeroLeakage(t *testing.T) {
	ctx := context.Background()
	secretEmail := "maya.chen@secretcorp.io"
	secretKey := "ghp_" + "1234567890AbCdEfGhIjKlMnOpQrStUvWx"
	lines := strings.Join([]string{
		`{"uid":"u1","prompt":"Draft a quick note to ` + secretEmail + ` about Q1.","completion":"On it."}`,
		`{"uid":"u2","prompt":"Here is my token ` + secretKey + `","completion":"Stored."}`,
		`{"uid":"u3","prompt":"What is 2+2?","completion":"4"}`,
	}, "\n") + "\n"

	sc, err := corpus.New(corpus.Config{Mode: corpus.ModeSynthetic})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	rep, err := sc.ScrubJSONL(ctx, strings.NewReader(lines), &out)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RecordsRead != 3 || rep.RecordsKept != 2 || rep.RecordsDropped != 1 {
		t.Fatalf("unexpected report counts: %+v", rep)
	}
	if rep.IdentityKeysStripped != 3 {
		t.Fatalf("expected 3 identity keys stripped, got %d", rep.IdentityKeysStripped)
	}
	if rep.RedactionsByKind[afprivacy.Email] != 1 || rep.DropsByReason["secret_or_credential"] != 1 {
		t.Fatalf("unexpected redaction/drop breakdown: %+v", rep)
	}

	// Ensure report JSON contains zero raw PII.
	repBytes, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(repBytes), secretEmail) || strings.Contains(string(repBytes), secretKey) {
		t.Fatalf("report leaked raw PII: %s", repBytes)
	}

	// Running AuditJSONL on the scrubbed output must find 0 residual detections!
	audit, err := sc.AuditJSONL(ctx, bytes.NewReader(out.Bytes()), 20)
	if err != nil {
		t.Fatal(err)
	}
	if audit.RecordsFlagged != 0 || audit.DetectionsTotal != 0 {
		t.Fatalf("expected 0 residual findings on scrubbed output, got %+v\nout=%s", audit, out.String())
	}
}
