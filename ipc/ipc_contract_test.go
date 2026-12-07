package ipc

import (
	"encoding/json"
	"testing"
)

// TestHorizonWireContract verifies the JSON wire schema consumed by Gens-Launcher-Rust
// (frontend/src/types/ipc.ts & src-tauri/src/horizon/runner.rs).
func TestHorizonWireContract(t *testing.T) {
	t.Run("ProgressMessage", func(t *testing.T) {
		raw, err := json.Marshal(ProgressMessage{
			Type:     "PROGRESS",
			Step:     "APPLYING_DELTA",
			Value:    42,
			Instance: "Survie",
			Delta:    "delta_1.zip",
		})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		for _, k := range []string{"type", "step", "value", "instance", "delta"} {
			if _, ok := m[k]; !ok {
				t.Errorf("missing wire key %q in ProgressMessage: %s", k, raw)
			}
		}
	})

	t.Run("BaseErrorMessage", func(t *testing.T) {
		raw, err := json.Marshal(BaseMessage{
			Type:      "ERROR",
			Message:   "token expired",
			ErrorCode: "AUTH_EXPIRED",
			Instance:  "Survie",
		})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		for _, k := range []string{"type", "message", "errorCode", "instance"} {
			if _, ok := m[k]; !ok {
				t.Errorf("missing wire key %q in BaseMessage: %s", k, raw)
			}
		}
	})

	t.Run("CloudListMessage", func(t *testing.T) {
		ts := "2026-01-01T00:00:00Z"
		raw, err := json.Marshal(CloudListMessage{
			Type: "CLOUD_LIST",
			Data: []string{"Survie"},
			RichData: []RichInstanceInfo{{
				Name:       "Survie",
				RealName:   "Survie",
				DeltaCount: 2,
				SizeBytes:  1024,
				LastBackup: &ts,
			}},
		})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		for _, k := range []string{"type", "data", "richData"} {
			if _, ok := m[k]; !ok {
				t.Errorf("missing wire key %q in CloudListMessage: %s", k, raw)
			}
		}
	})

	t.Run("QuotaMessage", func(t *testing.T) {
		raw, err := json.Marshal(QuotaMessage{
			Type:         "QUOTA",
			Provider:     "google",
			UsedBytes:    100,
			TotalBytes:   1000,
			HorizonUsed:  50,
			HorizonBytes: 50,
			Instances:    []QuotaInstance{{Name: "Survie", Bytes: 50, DeltaCount: 1}},
		})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		for _, k := range []string{"type", "provider", "usedBytes", "totalBytes", "horizonUsed", "horizonBytes", "instances"} {
			if _, ok := m[k]; !ok {
				t.Errorf("missing wire key %q in QuotaMessage: %s", k, raw)
			}
		}
	})
}
