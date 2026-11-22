package peer

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brockchain/internal/chain"
)

func logRecords(t *testing.T, output string) []map[string]any {
	t.Helper()
	var records []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func TestLogLevelFilteringAndTransactionVisibility(t *testing.T) {
	genesis, tx, _ := networkFixture(t)
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			var output bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: level}))
			store, err := chain.NewStore(genesis)
			if err != nil {
				t.Fatal(err)
			}
			node, err := New(store, nil, WithLogger(logger))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := node.acceptTransaction(tx); err != nil {
				t.Fatal(err)
			}
			node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/status", nil))
			bad := tx
			bad.Signature[0] ^= 1
			if _, err := node.acceptTransaction(bad); err == nil {
				t.Fatal("invalid signature accepted")
			}
			seen := make(map[string]bool)
			for _, record := range logRecords(t, output.String()) {
				seen[record["level"].(string)] = true
				if record["msg"] == "transaction accepted" {
					id, err := tx.ID()
					if err != nil {
						t.Fatal(err)
					}
					if record["transaction_id"] != id.String() || record["pending"] != float64(1) {
						t.Fatal("transaction context missing from log")
					}
				}
			}
			for _, candidate := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn} {
				if seen[candidate.String()] != (candidate >= level) {
					t.Fatalf("incorrect %s filtering at %s", candidate, level)
				}
			}
			if strings.Contains(output.String(), tx.Memo) {
				t.Fatal("memo contents leaked into logs")
			}
		})
	}
}

func TestPersistenceFailureLogsAtError(t *testing.T) {
	genesis, tx, _ := networkFixture(t)
	parent := t.TempDir()
	directory := filepath.Join(parent, "data")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := chain.Open(filepath.Join(directory, "chain.json"), genesis)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(directory, filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	node, err := New(store, nil, WithLogger(slog.New(slog.NewJSONHandler(&output, nil))))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node.acceptTransaction(tx); err == nil {
		t.Fatal("snapshot write unexpectedly succeeded")
	}
	records := logRecords(t, output.String())
	if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["error"] == nil {
		t.Fatal("persistence failure not logged at ERROR", records)
	}
}

func TestHTTPRejectionsHaveLevelAndStatus(t *testing.T) {
	var output bytes.Buffer
	node, err := New(testStore(t), nil, WithLogger(slog.New(slog.NewJSONHandler(&output, nil))))
	if err != nil {
		t.Fatal(err)
	}
	node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(
		http.MethodPost, "/v1/transactions", strings.NewReader("{")))
	records := logRecords(t, output.String())
	if len(records) != 1 || records[0]["level"] != "WARN" || records[0]["status"] != float64(400) {
		t.Fatal("HTTP rejection missing status and warning level", records)
	}
}
