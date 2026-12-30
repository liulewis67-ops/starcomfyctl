package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"starcomfyctl/internal/cli"
)

func makeTinyPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{R: r, G: g, B: b, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func runCLI(t *testing.T, ctx context.Context, args ...string) (int, map[string]any, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	rc := cli.Execute(ctx, args, &stdout, &stderr)
	raw := stdout.Bytes()

	hasJSON := false
	for _, a := range args {
		if a == "--json" {
			hasJSON = true
			break
		}
	}
	if hasJSON {
		if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Count(raw, []byte("\n")) != 1 || bytes.Contains(raw, []byte("\r")) {
			t.Fatalf("invalid JSON framing for %v: %q", args, string(raw))
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("invalid JSON output for %v: %v (%s)", args, err, string(raw))
		}
		return rc, parsed, stderr.String()
	}
	return rc, nil, stdout.String() + stderr.String()
}

type mockComfyServer struct {
	mu           sync.Mutex
	gpuName      string
	vramTotal    int64
	authRedirect bool
	authHTML     bool
	expectCFID   string
	expectCFSec  string

	uploads  []string
	prompts  []map[string]any
	history  map[string]map[string]any
	running  []string
	pending  []string
	mediaPNG []byte
}

func (m *mockComfyServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		if m.authRedirect {
			w.Header().Set("Location", "https://access.example.com/login")
			w.WriteHeader(http.StatusFound)
			return
		}
		if m.authHTML {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Cloudflare Access Login</body></html>"))
			return
		}
		if m.expectCFID != "" {
			if r.Header.Get("CF-Access-Client-Id") != m.expectCFID || r.Header.Get("CF-Access-Client-Secret") != m.expectCFSec {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"forbidden"}`))
				return
			}
		}

		writeJSON := func(code int, v any) {
			b, _ := json.Marshal(v)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = w.Write(b)
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/system_stats":
			writeJSON(200, map[string]any{
				"system": map[string]any{},
				"devices": []map[string]any{
					{"name": m.gpuName, "type": "cuda", "index": 0, "vram_total": m.vramTotal, "vram_free": m.vramTotal},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/object_info":
			nodes := []string{
				"UNETLoader", "CLIPLoader", "VAELoader", "EmptyLatentImage", "EmptyFlux2LatentImage",
				"CLIPTextEncode", "ConditioningZeroOut", "KSampler", "KSamplerAdvanced", "VAEDecode",
				"SaveImage", "SaveVideo", "CreateVideo", "LoraLoaderModelOnly", "ModelSamplingFlux",
				"LoadImage", "TextEncodeQwenImageEditPlus", "FluxKontextMultiReferenceLatentMethod",
				"FluxKontextImageScale", "ModelSamplingAuraFlow", "VAEEncode", "CFGGuider",
				"RandomNoise", "KSamplerSelect", "BasicScheduler", "SamplerCustomAdvanced",
				"Wan22ImageToVideoLatent", "EmptyHunyuanLatentVideo", "WanImageToVideo", "ModelSamplingSD3",
			}
			cat := make(map[string]any, len(nodes))
			for _, n := range nodes {
				cat[n] = map[string]any{
					"name":        n,
					"input":       map[string]any{"required": map[string]any{}, "optional": map[string]any{}},
					"output_node": n == "SaveImage" || n == "SaveVideo",
				}
			}
			writeJSON(200, cat)

		case r.Method == http.MethodPost && r.URL.Path == "/upload/image":
			if err := r.ParseMultipartForm(10 << 20); err != nil {
				writeJSON(400, map[string]any{"error": "bad_multipart"})
				return
			}
			f, hdr, err := r.FormFile("image")
			if err != nil {
				writeJSON(400, map[string]any{"error": "missing_image"})
				return
			}
			_ = f.Close()
			m.uploads = append(m.uploads, hdr.Filename)
			writeJSON(200, map[string]any{
				"name":      hdr.Filename,
				"subfolder": "uploaded",
				"type":      "input",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/prompt":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.prompts = append(m.prompts, body)
			pid := "prompt-test-001"
			writeJSON(200, map[string]any{"prompt_id": pid, "number": len(m.prompts), "node_errors": map[string]any{}})

		case r.Method == http.MethodGet && r.URL.Path == "/queue":
			runArr := make([][]any, 0, len(m.running))
			for i, pid := range m.running {
				runArr = append(runArr, []any{i, pid})
			}
			pendArr := make([][]any, 0, len(m.pending))
			for i, pid := range m.pending {
				pendArr = append(pendArr, []any{i, pid})
			}
			writeJSON(200, map[string]any{"queue_running": runArr, "queue_pending": pendArr})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/history/"):
			pid := strings.TrimPrefix(r.URL.Path, "/history/")
			if entry, ok := m.history[pid]; ok {
				writeJSON(200, map[string]any{pid: entry})
				return
			}
			writeJSON(200, map[string]any{})

		case r.Method == http.MethodGet && r.URL.Path == "/view":
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(200)
			_, _ = w.Write(m.mediaPNG)

		default:
			writeJSON(404, map[string]any{})
		}
	})
}

func TestSyntaxHelpAndInitProfileCommands(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("STARCOMFYCTL_HOME", home)
	t.Setenv("STARCOMFYCTL_PROFILE", "")

	// 1. version requires no config
	rc, obj, _ := runCLI(t, context.Background(), "--json", "version")
	if rc != 0 || obj["data"].(map[string]any)["contract_version"] != "1.0" {
		t.Fatalf("version failed: rc=%d obj=%v", rc, obj)
	}

	// 2. --help exits 0 without config; --help + --json exits 2
	rc, _, helpOut := runCLI(t, context.Background(), "--help")
	if rc != 0 || !strings.Contains(helpOut, "starcomfyctl") {
		t.Fatalf("--help failed: rc=%d out=%s", rc, helpOut)
	}
	rc, obj, _ = runCLI(t, context.Background(), "generate", "--help", "--json")
	if rc != 2 || obj["error"].(map[string]any)["code"] != "INVALID_ARGUMENT" {
		t.Fatalf("--help --json must exit 2: rc=%d obj=%v", rc, obj)
	}

	// 3. Bare --json, boolean=true, --profile on version/jobs, unimplemented P1 flag --frames
	for _, badArgs := range [][]string{
		{"--json"},
		{"version", "--json=true", "--json"},
		{"version", "--profile", "local", "--json"},
		{"jobs", "list", "--profile", "local", "--json"},
		{"generate", "--prompt", "hi", "--frames", "81", "--json"},
	} {
		rc, obj, _ := runCLI(t, context.Background(), badArgs...)
		if rc != 2 || obj["error"].(map[string]any)["code"] != "INVALID_ARGUMENT" {
			t.Fatalf("expected exit 2 INVALID_ARGUMENT for %v, got rc=%d obj=%v", badArgs, rc, obj)
		}
	}

	// 4. init idempotency & profile list/show/use
	rc, obj, _ = runCLI(t, context.Background(), "init", "--json")
	if rc != 0 || obj["data"].(map[string]any)["created"] != true {
		t.Fatalf("first init expected created=true: rc=%d obj=%v", rc, obj)
	}
	rc, obj, _ = runCLI(t, context.Background(), "init", "--json")
	if rc != 0 || obj["data"].(map[string]any)["created"] != false {
		t.Fatalf("second init expected created=false: rc=%d obj=%v", rc, obj)
	}
	rc, obj, _ = runCLI(t, context.Background(), "profile", "list", "--json")
	if rc != 0 || obj["data"].(map[string]any)["current"] != "local" {
		t.Fatalf("profile list failed: rc=%d obj=%v", rc, obj)
	}
}

func TestHTTPFullLifecycleAuthAutoGPUNoOutputAndTargetChanged(t *testing.T) {
	pngBytes := makeTinyPNG(t, 42, 128, 200)
	altPNG := makeTinyPNG(t, 99, 10, 10)

	mock := &mockComfyServer{
		gpuName:   "cuda:0 NVIDIA A100-SXM4-80GB",
		vramTotal: 80 * 1024 * 1024 * 1024,
		history:   make(map[string]map[string]any),
		mediaPNG:  pngBytes,
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	root := t.TempDir()
	home := filepath.Join(root, "home")
	ws := filepath.Join(root, "中文 工作区")
	for _, d := range []string{home, filepath.Join(ws, "assets"), filepath.Join(ws, "outputs"), filepath.Join(ws, "workflows")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(ws, "assets", "ref.png"), pngBytes, 0o600)
	// Prompt file with UTF-8 BOM
	bomPrompt := append([]byte{0xEF, 0xBB, 0xBF}, []byte("把海报标题改为经略时代\n保留构图")...)
	_ = os.WriteFile(filepath.Join(ws, "assets", "prompt.txt"), bomPrompt, 0o600)

	cfgPath := filepath.Join(home, "config.toml")
	writeCfg := func(serverURL, authBlock string) {
		content := `# comment preserved
schema_version = 1
[defaults]
profile = "http-auto"
generate = "krea2"
edit = "qwen"
video = "wan22"
[paths]
workspace = "` + filepath.ToSlash(ws) + `"
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"
[profiles.http-auto]
backend = "http"
gpu = "auto"
url = "` + serverURL + `"
` + authBlock + `
[profiles.http-l4]
backend = "http"
gpu = "l4"
url = "` + serverURL + `"
`
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(srv.URL, "")
	t.Setenv("STARCOMFYCTL_HOME", home)
	t.Setenv("STARCOMFYCTL_PROFILE", "")

	// 1. profile use preserves comments and updates defaults.profile
	rc, obj, _ := runCLI(t, context.Background(), "profile", "use", "http-l4", "--json")
	if rc != 0 || obj["data"].(map[string]any)["previous"] != "http-auto" || obj["data"].(map[string]any)["current"] != "http-l4" {
		t.Fatalf("profile use failed: rc=%d obj=%v", rc, obj)
	}
	rawCfg, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(rawCfg), "# comment preserved") {
		t.Fatal("profile use stripped comments")
	}
	_, _, _ = runCLI(t, context.Background(), "profile", "use", "http-auto", "--json")

	// 2. Auto GPU routes >=70 GiB A100 to qwen_edit_a100 with --prompt-file (BOM stripped)
	rc, obj, _ = runCLI(t, context.Background(), "edit", "--image", "assets/ref.png", "--prompt-file", "assets/prompt.txt", "--dry-run", "--json")
	if rc != 0 || obj["data"].(map[string]any)["workflow"] != "qwen_edit_a100" {
		t.Fatalf("expected auto A100 80GB -> qwen_edit_a100, got rc=%d obj=%v", rc, obj)
	}

	// 3. 40 GiB A100 & L40S must return GPU_SELECTION_REQUIRED (exit 4)
	mock.mu.Lock()
	mock.vramTotal = 40 * 1024 * 1024 * 1024
	mock.mu.Unlock()
	rc, obj, _ = runCLI(t, context.Background(), "generate", "--prompt", "test", "--dry-run", "--json")
	if rc != 4 || obj["error"].(map[string]any)["code"] != "GPU_SELECTION_REQUIRED" {
		t.Fatalf("expected 40GB A100 -> GPU_SELECTION_REQUIRED (exit 4), got rc=%d obj=%v", rc, obj)
	}
	mock.mu.Lock()
	mock.gpuName = "cuda:0 NVIDIA L40S"
	mock.vramTotal = 48 * 1024 * 1024 * 1024
	mock.mu.Unlock()
	rc, obj, _ = runCLI(t, context.Background(), "generate", "--prompt", "test", "--dry-run", "--json")
	if rc != 4 || obj["error"].(map[string]any)["code"] != "GPU_SELECTION_REQUIRED" {
		t.Fatalf("expected L40S -> GPU_SELECTION_REQUIRED (exit 4), got rc=%d obj=%v", rc, obj)
	}

	// Restore L4 GPU
	mock.mu.Lock()
	mock.gpuName = "cuda:0 NVIDIA L4"
	mock.vramTotal = 24 * 1024 * 1024 * 1024
	mock.mu.Unlock()

	// 4. 302 redirect & HTML login page -> AUTH_REQUIRED (exit 3) + doctor diagnostics
	mock.mu.Lock()
	mock.authRedirect = true
	mock.mu.Unlock()
	rc, obj, _ = runCLI(t, context.Background(), "doctor", "--json")
	if rc != 3 || obj["error"].(map[string]any)["code"] != "AUTH_REQUIRED" {
		t.Fatalf("expected 302 -> AUTH_REQUIRED (exit 3), got rc=%d obj=%v", rc, obj)
	}
	mock.mu.Lock()
	mock.authRedirect = false
	mock.authHTML = true
	mock.mu.Unlock()
	rc, obj, _ = runCLI(t, context.Background(), "doctor", "--json")
	if rc != 3 || obj["error"].(map[string]any)["code"] != "AUTH_REQUIRED" {
		t.Fatalf("expected HTML login -> AUTH_REQUIRED (exit 3), got rc=%d obj=%v", rc, obj)
	}
	mock.mu.Lock()
	mock.authHTML = false
	mock.mu.Unlock()

	// 5. Cloudflare Access headers sent & never leaked in output
	secretVal := "SUPER_SECRET_CF_TOKEN_VALUE_999"
	writeCfg(srv.URL, `auth = "cloudflare"
client_id_env = "TEST_CF_ID"
client_secret_env = "TEST_CF_SEC"`)
	t.Setenv("TEST_CF_ID", "client-id-123")
	t.Setenv("TEST_CF_SEC", secretVal)
	mock.mu.Lock()
	mock.expectCFID = "client-id-123"
	mock.expectCFSec = secretVal
	mock.mu.Unlock()

	rc, obj, stderrStr := runCLI(t, context.Background(), "doctor", "--json")
	if rc != 0 {
		t.Fatalf("doctor with Cloudflare Access failed: rc=%d obj=%v", rc, obj)
	}
	rawDoctorJSON, _ := json.Marshal(obj)
	if strings.Contains(string(rawDoctorJSON), secretVal) || strings.Contains(stderrStr, secretVal) {
		t.Fatal("credential value leaked into output!")
	}

	// 6. Submit edit with image upload -> status RUNNING -> COMPLETED -> fetch -> OUTPUT_CONFLICT
	mock.mu.Lock()
	mock.running = []string{"prompt-test-001"}
	mock.mu.Unlock()

	rc, obj, _ = runCLI(t, context.Background(), "edit", "--image", "assets/ref.png", "--prompt-file", "assets/prompt.txt", "--seed", "77", "--request-id", "edit-job-1", "--json")
	if rc != 0 {
		t.Fatalf("edit submit failed: rc=%d obj=%v", rc, obj)
	}
	jobID := obj["data"].(map[string]any)["job_id"].(string)
	if len(mock.uploads) != 1 || len(mock.prompts) != 1 {
		t.Fatalf("expected 1 upload and 1 prompt, got uploads=%d prompts=%d", len(mock.uploads), len(mock.prompts))
	}

	// status sees RUNNING
	rc, obj, _ = runCLI(t, context.Background(), "status", jobID, "--json")
	if rc != 0 || obj["data"].(map[string]any)["status"] != "RUNNING" {
		t.Fatalf("expected RUNNING, got rc=%d obj=%v", rc, obj)
	}

	// wait cancellation via Ctrl+C (context cancel) -> exit 130 INTERRUPTED
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()
	rc, obj, _ = runCLI(t, cancelCtx, "wait", jobID, "--timeout", "30s", "--json")
	if rc != 130 || obj["error"].(map[string]any)["code"] != "INTERRUPTED" {
		t.Fatalf("expected exit 130 INTERRUPTED, got rc=%d obj=%v", rc, obj)
	}

	// Complete job in mock server (including a "temp" preview which must be ignored + 1 formal "output")
	mock.mu.Lock()
	mock.running = nil
	mock.history["prompt-test-001"] = map[string]any{
		"status": map[string]any{"status_str": "success", "completed": true},
		"outputs": map[string]any{
			"14": map[string]any{
				"images": []map[string]any{
					{"filename": "preview_tmp.png", "subfolder": "", "type": "temp"},
					{"filename": "final_0001.png", "subfolder": "", "type": "output"},
				},
			},
		},
	}
	mock.mu.Unlock()

	rc, obj, _ = runCLI(t, context.Background(), "wait", jobID, "--timeout", "10s", "--json")
	if rc != 0 || obj["data"].(map[string]any)["status"] != "COMPLETED" || obj["data"].(map[string]any)["media_count"] != float64(1) {
		t.Fatalf("expected COMPLETED media_count=1, got rc=%d obj=%v", rc, obj)
	}

	// Fetch first time -> reused=false; second time -> reused=true
	rc, obj, _ = runCLI(t, context.Background(), "fetch", jobID, "--json")
	if rc != 0 {
		t.Fatalf("fetch failed: rc=%d obj=%v", rc, obj)
	}
	arts := obj["data"].(map[string]any)["artifacts"].([]any)
	art0 := arts[0].(map[string]any)
	if art0["reused"] != false {
		t.Fatalf("expected reused=false on first fetch: %v", art0)
	}
	fetchedPath := art0["path"].(string)

	rc, obj, _ = runCLI(t, context.Background(), "fetch", jobID, "--json")
	if rc != 0 || obj["data"].(map[string]any)["artifacts"].([]any)[0].(map[string]any)["reused"] != true {
		t.Fatalf("expected reused=true on second fetch: rc=%d obj=%v", rc, obj)
	}

	// Tamper local output file with different bytes -> fetch must refuse overwrite with OUTPUT_CONFLICT (exit 9)
	_ = os.WriteFile(fetchedPath, altPNG, 0o600)
	rc, obj, _ = runCLI(t, context.Background(), "fetch", jobID, "--json")
	if rc != 9 || obj["error"].(map[string]any)["code"] != "OUTPUT_CONFLICT" {
		t.Fatalf("expected exit 9 OUTPUT_CONFLICT, got rc=%d obj=%v", rc, obj)
	}

	// 7. TARGET_CHANGED (exit 3) when profile URL is modified
	writeCfg("http://127.0.0.1:9999", `auth = "cloudflare"
client_id_env = "TEST_CF_ID"
client_secret_env = "TEST_CF_SEC"`)
	rc, obj, _ = runCLI(t, context.Background(), "status", jobID, "--json")
	if rc != 3 || obj["error"].(map[string]any)["code"] != "TARGET_CHANGED" {
		t.Fatalf("expected exit 3 TARGET_CHANGED, got rc=%d obj=%v", rc, obj)
	}

	// 8. JOB_NOT_FOUND (exit 9) vs malformed ID (exit 2)
	rc, obj, _ = runCLI(t, context.Background(), "jobs", "show", "00000000000000000000000000000000", "--json")
	if rc != 9 || obj["error"].(map[string]any)["code"] != "JOB_NOT_FOUND" {
		t.Fatalf("expected exit 9 JOB_NOT_FOUND, got rc=%d obj=%v", rc, obj)
	}
	rc, obj, _ = runCLI(t, context.Background(), "jobs", "show", "NOT-HEX", "--json")
	if rc != 2 || obj["error"].(map[string]any)["code"] != "INVALID_ARGUMENT" {
		t.Fatalf("expected exit 2 INVALID_ARGUMENT, got rc=%d obj=%v", rc, obj)
	}
}

func TestNoOutputAndExecutionFailedExitSemantics(t *testing.T) {
	mock := &mockComfyServer{
		gpuName:   "cuda:0 NVIDIA L4",
		vramTotal: 24 * 1024 * 1024 * 1024,
		history:   make(map[string]map[string]any),
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	root := t.TempDir()
	home := filepath.Join(root, "home")
	ws := filepath.Join(root, "ws")
	for _, d := range []string{home, filepath.Join(ws, "assets"), filepath.Join(ws, "outputs"), filepath.Join(ws, "workflows")} {
		_ = os.MkdirAll(d, 0o755)
	}
	cfg := `schema_version = 1
[defaults]
profile = "local"
[paths]
workspace = "` + filepath.ToSlash(ws) + `"
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"
[profiles.local]
backend = "http"
gpu = "l4"
url = "` + srv.URL + `"
`
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600)
	t.Setenv("STARCOMFYCTL_HOME", home)

	// Submit job 1: finishes with 0 formal outputs (temp preview only) -> COMPLETED + NO_OUTPUT warning; fetch exits 6 NO_OUTPUT
	rc, obj, _ := runCLI(t, context.Background(), "generate", "--prompt", "空输出测试", "--request-id", "no-out-1", "--json")
	if rc != 0 {
		t.Fatalf("submit failed: %v", obj)
	}
	jid1 := obj["data"].(map[string]any)["job_id"].(string)
	mock.mu.Lock()
	mock.history["prompt-test-001"] = map[string]any{
		"status":  map[string]any{"status_str": "success", "completed": true},
		"outputs": map[string]any{},
	}
	mock.mu.Unlock()

	rc, obj, _ = runCLI(t, context.Background(), "wait", jid1, "--json")
	if rc != 0 || obj["data"].(map[string]any)["next_action"] != "INSPECT_OUTPUT" {
		t.Fatalf("expected wait exit 0 + INSPECT_OUTPUT on NO_OUTPUT, got rc=%d obj=%v", rc, obj)
	}
	warns := obj["warnings"].([]any)
	if len(warns) != 1 || warns[0] != "NO_OUTPUT" {
		t.Fatalf("expected NO_OUTPUT warning, got %v", warns)
	}
	rc, obj, _ = runCLI(t, context.Background(), "fetch", jid1, "--json")
	if rc != 6 || obj["error"].(map[string]any)["code"] != "NO_OUTPUT" || obj["error"].(map[string]any)["retryable"] != false {
		t.Fatalf("expected fetch exit 6 NO_OUTPUT retryable=false, got rc=%d obj=%v", rc, obj)
	}

	// Submit job 2: execution fails -> status exits 0 (status=FAILED), wait & fetch exit 7 EXECUTION_FAILED
	mock.mu.Lock()
	mock.history["prompt-test-001"] = map[string]any{
		"status": map[string]any{"status_str": "error", "completed": false},
	}
	mock.mu.Unlock()

	rc, obj, _ = runCLI(t, context.Background(), "generate", "--prompt", "失败测试", "--request-id", "fail-1", "--json")
	if rc != 0 {
		t.Fatalf("submit 2 failed: %v", obj)
	}
	jid2 := obj["data"].(map[string]any)["job_id"].(string)

	rc, obj, _ = runCLI(t, context.Background(), "status", jid2, "--json")
	if rc != 0 || obj["data"].(map[string]any)["status"] != "FAILED" {
		t.Fatalf("status on FAILED job MUST exit 0, got rc=%d obj=%v", rc, obj)
	}
	rc, obj, _ = runCLI(t, context.Background(), "wait", jid2, "--json")
	if rc != 7 || obj["error"].(map[string]any)["code"] != "EXECUTION_FAILED" {
		t.Fatalf("wait on FAILED job MUST exit 7, got rc=%d obj=%v", rc, obj)
	}
	rc, obj, _ = runCLI(t, context.Background(), "fetch", jid2, "--json")
	if rc != 7 || obj["error"].(map[string]any)["code"] != "EXECUTION_FAILED" {
		t.Fatalf("fetch on FAILED job MUST exit 7, got rc=%d obj=%v", rc, obj)
	}
}
