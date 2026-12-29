# `afprivacy/corpus` — Open-Source Training Data PII Scrubber

`github.com/omniaura/agentflow/runtime/afprivacy/corpus` builds directly on AgentFlow's live-chat privacy layer (`runtime/afprivacy`) to provide **one-way PII scrubbing, identity stripping, sensitive-turn dropping, and zero-leakage auditing** for opt-in model training datasets.

## Why two layers on one engine?

- **Live chat (`afprivacy`):** replaces private values with deterministic per-conversation placeholders (`Email_482193`, `Person_300121`) so upstream providers never see raw values while the client swaps real values back in place.
- **Training datasets (`afprivacy/corpus`):** uses the exact same detectors plus corpus-specific rules (`SignedURL`, `Crypto`, `Handle`, `UserID`), runs each record with a **fresh ephemeral 32-byte random key** (discarded immediately), strips identity metadata keys, drops sensitive turns (secrets, payment/government IDs, medical/HIPAA cues), and rewrites remaining values into clean typed placeholders or natural per-record synthetic surrogates.

## Go SDK usage

```go
sc, err := corpus.New(corpus.Config{
    Mode:       corpus.ModeSynthetic, // or corpus.ModePlaceholder
    KnownNames: []string{"Alice Smith"},
})
if err != nil {
    return err
}

report, err := sc.ScrubJSONL(ctx, inFile, outFile)
```

## CLI (`cmd/afscrub`)

```bash
# Scrub a JSONL dataset with natural synthetic surrogates + audit report
go run ./cmd/afscrub \
  --in raw.jsonl \
  --out scrubbed.jsonl \
  --report audit.json \
  --mode synthetic

# Audit an existing dataset (exits non-zero if any residual PII is detected)
go run ./cmd/afscrub --audit-only --in scrubbed.jsonl
```
