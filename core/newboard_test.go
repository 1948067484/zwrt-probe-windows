package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBuildWorkflowInputs(t *testing.T) {
	block := "=== ZWRT-PROBE-BEGIN v1 ===\r\nMETA|ver=x\r\n=== ZWRT-PROBE-END lines=1 crc32=0x12345678 ==="
	inputs, err := BuildWorkflowInputs(NewBoardOptions{Vendor: "Acme", Model: "X1"}, block)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inputs["vendor"] != "acme" || inputs["model"] != "x1" || inputs["edition"] != "probe" || inputs["mdio_bus"] != "0" {
		t.Fatalf("unexpected inputs: %#v", inputs)
	}
	raw, err := base64.StdEncoding.DecodeString(inputs["probe_log_b64"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\r") || !strings.Contains(string(raw), "ZWRT-PROBE-END") {
		t.Fatalf("probe log not normalized: %q", string(raw))
	}
	if _, ok := inputs["override_json_b64"]; ok {
		t.Fatal("override should be absent by default")
	}
	inputs, err = BuildWorkflowInputs(NewBoardOptions{Vendor: "acme", Model: "x-2", Edition: "both", MDIOBus: "1",
		OverrideJSON: `{"nand_page_size":4096}`}, block)
	if err != nil {
		t.Fatal(err)
	}
	if inputs["edition"] != "both" || inputs["mdio_bus"] != "1" {
		t.Fatalf("unexpected inputs: %#v", inputs)
	}
	ov, _ := base64.StdEncoding.DecodeString(inputs["override_json_b64"])
	if string(ov) != `{"nand_page_size":4096}` {
		t.Fatalf("override mismatch: %q", ov)
	}
	if _, err := BuildWorkflowInputs(NewBoardOptions{Vendor: "Ac me", Model: "x1"}, block); err == nil {
		t.Fatal("expected invalid vendor error")
	}
	if _, err := BuildWorkflowInputs(NewBoardOptions{Vendor: "acme", Model: "x1"}, "no block"); err == nil {
		t.Fatal("expected missing block error")
	}
	if _, err := BuildWorkflowInputs(NewBoardOptions{Vendor: "acme", Model: "x1", OverrideJSON: "not json"}, block); err == nil {
		t.Fatal("expected invalid override json error")
	}
}

func TestExtractZipRejectsTraversal(t *testing.T) {
	data := makeZip(t, map[string]string{"../evil.txt": "x"})
	if _, err := ExtractZip(data, t.TempDir(), 1<<20); err == nil {
		t.Fatal("expected traversal rejection")
	}
	dest := t.TempDir()
	files, err := ExtractZip(makeZip(t, map[string]string{"stage/a.uimg": "1234", "stage/b.json": "{}"}), dest, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("want 2 files, got %d", len(files))
	}
	if _, err := os.Stat(filepath.Join(dest, "stage", "a.uimg")); err != nil {
		t.Fatal(err)
	}
}

func TestBuildNewBoardFromProbeEndToEnd(t *testing.T) {
	var dispatchedPayload map[string]any
	var dispatchCount int32
	var runsCalls int32
	var runCalls int32
	createdAt := time.Now().UTC().Truncate(time.Second)
	zipData := makeZip(t, map[string]string{
		"x1-zx279133-probe-ro-uboot2026.10-gf4149f4.uimg": "UIMG-DATA",
		"probe-to-uboot-report.json":                      `{"slug":"x1"}`,
		"new-board-support.patch":                         "diff",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("auth header = %q", got)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/actions/workflows/build-from-probe.yml/dispatches":
			atomic.AddInt32(&dispatchCount, 1)
			if err := json.NewDecoder(r.Body).Decode(&dispatchedPayload); err != nil {
				t.Errorf("decode dispatch: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/actions/workflows/build-from-probe.yml/runs":
			n := atomic.AddInt32(&runsCalls, 1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":4242,"status":"queued","html_url":"https://x/runs/4242","run_number":12,"created_at":%q}]}`,
				createdAt.Format(time.RFC3339))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/actions/runs/4242":
			n := atomic.AddInt32(&runCalls, 1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"id":4242,"status":"in_progress","html_url":"https://x/runs/4242","run_number":12}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":4242,"status":"completed","conclusion":"success","html_url":"https://x/runs/4242","run_number":12}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/actions/runs/4242/artifacts":
			_, _ = w.Write([]byte(`{"artifacts":[{"id":77,"name":"zwrt-newboard-acme-x1-12","size_in_bytes":123,"expired":false}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/actions/artifacts/77/zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dest := t.TempDir()
	client := &GitHubClient{BaseURL: srv.URL, Token: "test-token", HTTP: srv.Client()}
	res, err := client.BuildNewBoardFromProbe(context.Background(), NewBoardOptions{
		Vendor:       "acme",
		Model:        "x1",
		Repo:         "owner/repo",
		Ref:          "main",
		ArtifactsDir: dest,
		PollInterval: 5 * time.Millisecond,
		RunTimeout:   5 * time.Second,
		ArtifactWait: 200 * time.Millisecond,
	}, "=== ZWRT-PROBE-BEGIN v1 ===\nMETA|ver=x\n=== ZWRT-PROBE-END lines=1 crc32=0x12345678 ===")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&dispatchCount) != 1 {
		t.Fatalf("dispatch count = %d", dispatchCount)
	}
	if res.RunID != 4242 || res.Conclusion != "success" || res.ArtifactName != "zwrt-newboard-acme-x1-12" {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.UIMG == "" || res.Report == "" {
		t.Fatalf("missing uimg/report: %#v", res)
	}
	if _, err := os.Stat(res.UIMG); err != nil {
		t.Fatal(err)
	}
	inputs, _ := dispatchedPayload["inputs"].(map[string]any)
	if dispatchedPayload["ref"] != "main" || inputs["vendor"] != "acme" || inputs["edition"] != "probe" {
		t.Fatalf("unexpected dispatch payload: %#v", dispatchedPayload)
	}
}

func TestBuildNewBoardFromProbeFailureConclusion(t *testing.T) {
	createdAt := time.Now().UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/actions/workflows/build-from-probe.yml/dispatches":
			w.WriteHeader(http.StatusNoContent)
		case "/repos/o/r/actions/workflows/build-from-probe.yml/runs":
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":1,"status":"queued","created_at":%q}]}`, createdAt)
		case "/repos/o/r/actions/runs/1":
			_, _ = w.Write([]byte(`{"id":1,"status":"completed","conclusion":"failure","html_url":"https://x/1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &GitHubClient{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	_, err := c.BuildNewBoardFromProbe(context.Background(), NewBoardOptions{
		Vendor: "acme", Model: "x1", Repo: "o/r", PollInterval: 5 * time.Millisecond, RunTimeout: 2 * time.Second,
	}, "=== ZWRT-PROBE-BEGIN v1 ===\nX\n=== ZWRT-PROBE-END lines=1 crc32=0x0 ===")
	if err == nil || !strings.Contains(err.Error(), "conclusion=failure") {
		t.Fatalf("expected failure conclusion error, got %v", err)
	}
}
