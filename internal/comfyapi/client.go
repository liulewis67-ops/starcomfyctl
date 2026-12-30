package comfyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/config"
	"starcomfyctl/internal/store"
)

const (
	a100MinVRAMBytes int64 = 70 * 1024 * 1024 * 1024 // 70 GiB conservative routing threshold
	maxJSONReadBytes int64 = 64 * 1024 * 1024        // 64 MiB cap on metadata responses
)

// DeviceStats describes one GPU/device entry from ComfyUI GET /system_stats.
type DeviceStats struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Index     int    `json:"index"`
	VRAMTotal int64  `json:"vram_total"`
	VRAMFree  int64  `json:"vram_free"`
}

// Stats holds parsed ComfyUI GET /system_stats payload.
type Stats struct {
	System  map[string]any `json:"system"`
	Devices []DeviceStats  `json:"devices"`
}

// ImageRef holds the server-side reference returned by ComfyUI POST /upload/image.
type ImageRef struct {
	Name      string `json:"name"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

// WorkflowValue formats ImageRef for ComfyUI LoadImage.inputs.image.
func (r ImageRef) WorkflowValue() string {
	if r.Subfolder == "" {
		return r.Name
	}
	return strings.Trim(r.Subfolder, "/") + "/" + r.Name
}

// Ack holds the response returned by ComfyUI POST /prompt.
type Ack struct {
	PromptID string
}

// HistoryEntry summarizes a job's execution outcome from ComfyUI GET /history/{prompt_id}.
type HistoryEntry struct {
	Completed bool
	Failed    bool
	Outputs   []store.RemoteOutputRef
}

// QueueSnapshot summarizes running and pending prompt IDs from ComfyUI GET /queue.
type QueueSnapshot struct {
	Running map[string]bool
	Pending map[string]bool
}

// Event represents an optional WebSocket progress event (reserved for P1 EventSource).
type Event struct {
	Type     string
	PromptID string
}

// EventSource defines the optional real-time progress subscription capability.
type EventSource interface {
	Subscribe(ctx context.Context, clientID string) (<-chan Event, error)
}

// ComfyClient defines the ComfyUI native HTTP protocol boundary.
type ComfyClient interface {
	SystemStats(ctx context.Context) (Stats, error)
	ObjectInfo(ctx context.Context) (map[string]any, error)
	UploadImage(ctx context.Context, filename string, raw []byte) (ImageRef, error)
	SubmitPrompt(ctx context.Context, clientID string, graph map[string]any) (Ack, error)
	History(ctx context.Context, promptID string) (HistoryEntry, bool, error)
	Queue(ctx context.Context) (QueueSnapshot, error)
	Download(ctx context.Context, ref store.RemoteOutputRef, dst io.Writer) error
}

// Client implements ComfyClient over Go standard net/http with Cloudflare Access and redirect protection.
type Client struct {
	baseURL      string
	authMode     string
	clientIDEnv  string
	secretEnv    string
	httpClient   *http.Client

	mu           sync.Mutex
	cachedStats  *Stats
	cachedObject map[string]any
}

// NewClient constructs a ComfyUI HTTP client for the given validated HTTP profile.
func NewClient(p config.ProfileConfig, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &Client{
		baseURL:     strings.TrimRight(p.URL, "/"),
		authMode:    p.Auth,
		clientIDEnv: p.ClientIDEnv,
		secretEnv:   p.ClientSecretEnv,
		httpClient: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Never follow redirects (especially with credentials); treat 3xx as AUTH_REQUIRED.
				return http.ErrUseLastResponse
			},
		},
	}
}

// CheckAuthReady verifies required credential environment variables exist without exposing values.
func (c *Client) CheckAuthReady() (clientID, clientSecret string, err error) {
	if c.authMode != "cloudflare" {
		return "", "", nil
	}
	id := os.Getenv(c.clientIDEnv)
	sec := os.Getenv(c.secretEnv)
	if strings.TrimSpace(id) == "" || strings.TrimSpace(sec) == "" {
		return "", "", apperr.New(apperr.CodeAuthRequired, fmt.Sprintf("缺少 Cloudflare Access 凭据环境变量 (%s / %s)。", c.clientIDEnv, c.secretEnv))
	}
	return id, sec, nil
}

func (c *Client) attachHeaders(req *http.Request) error {
	id, sec, err := c.CheckAuthReady()
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.authMode == "cloudflare" {
		req.Header.Set("CF-Access-Client-Id", id)
		req.Header.Set("CF-Access-Client-Secret", sec)
	}
	return nil
}

// SystemStats queries GET /system_stats (cached within the short-lived CLI process).
func (c *Client) SystemStats(ctx context.Context) (Stats, error) {
	c.mu.Lock()
	if c.cachedStats != nil {
		st := *c.cachedStats
		c.mu.Unlock()
		return st, nil
	}
	c.mu.Unlock()

	body, err := c.doReadOnlyJSON(ctx, "/system_stats", apperr.CodeBackendUnavailable)
	if err != nil {
		return Stats{}, err
	}
	var stats Stats
	if err := json.Unmarshal(body, &stats); err != nil {
		return Stats{}, apperr.NewRetryableRead(apperr.CodeBackendUnavailable, "解析 /system_stats JSON 响应失败。")
	}

	c.mu.Lock()
	c.cachedStats = &stats
	c.mu.Unlock()
	return stats, nil
}

// ObjectInfo queries GET /object_info (cached within the short-lived CLI process).
func (c *Client) ObjectInfo(ctx context.Context) (map[string]any, error) {
	c.mu.Lock()
	if c.cachedObject != nil {
		obj := c.cachedObject
		c.mu.Unlock()
		return obj, nil
	}
	c.mu.Unlock()

	body, err := c.doReadOnlyJSON(ctx, "/object_info", apperr.CodeBackendUnavailable)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var catalog map[string]any
	if err := dec.Decode(&catalog); err != nil || catalog == nil {
		return nil, apperr.NewRetryableRead(apperr.CodeBackendUnavailable, "解析 /object_info JSON 响应失败。")
	}

	c.mu.Lock()
	c.cachedObject = catalog
	c.mu.Unlock()
	return catalog, nil
}

// UploadImage uploads a single reference image via POST /upload/image (multipart/form-data field "image").
func (c *Client) UploadImage(ctx context.Context, filename string, raw []byte) (ImageRef, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("image", filename)
	if err != nil {
		return ImageRef{}, apperr.New(apperr.CodeInternalError, "构造图片上传请求失败。").WithCause(err)
	}
	if _, err := part.Write(raw); err != nil {
		return ImageRef{}, apperr.New(apperr.CodeInternalError, "写入上传缓冲区失败。").WithCause(err)
	}
	_ = mw.WriteField("overwrite", "true")
	if err := mw.Close(); err != nil {
		return ImageRef{}, apperr.New(apperr.CodeInternalError, "封装上传表单失败。").WithCause(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/upload/image", &body)
	if err != nil {
		return ImageRef{}, apperr.New(apperr.CodeInternalError, "构造上传请求失败。").WithCause(err)
	}
	if err := c.attachHeaders(req); err != nil {
		return ImageRef{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if isInterrupted(ctx, err) {
			return ImageRef{}, apperr.New(apperr.CodeInterrupted, "上传图片被中断。")
		}
		return ImageRef{}, apperr.New(apperr.CodeBackendUnavailable, "上传参考图失败，无法连接 ComfyUI 服务。")
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if readErr != nil {
		return ImageRef{}, apperr.New(apperr.CodeBackendUnavailable, "读取图片上传响应失败。")
	}
	if authErr := checkAuthOrHTML(resp, respBody); authErr != nil {
		return ImageRef{}, authErr
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return ImageRef{}, apperr.New(apperr.CodeSubmissionRejected, fmt.Sprintf("服务端拒绝上传参考图 (HTTP %d)。", resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ImageRef{}, apperr.New(apperr.CodeBackendUnavailable, fmt.Sprintf("上传参考图服务异常 (HTTP %d)。", resp.StatusCode))
	}

	var ref ImageRef
	if err := json.Unmarshal(respBody, &ref); err != nil || strings.TrimSpace(ref.Name) == "" {
		return ImageRef{}, apperr.New(apperr.CodeBackendUnavailable, "服务端返回的图片上传回执缺少有效文件名。")
	}
	return ref, nil
}

// SubmitPrompt sends POST /prompt once with NO transparent retries.
// Any ambiguous post-send failure (dropped connection, timeout, non-JSON, missing prompt_id) returns SUBMISSION_UNKNOWN (exit 8).
func (c *Client) SubmitPrompt(ctx context.Context, clientID string, graph map[string]any) (Ack, error) {
	payload := map[string]any{
		"client_id": clientID,
		"prompt":    graph,
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return Ack{}, apperr.New(apperr.CodeInternalError, "序列化工作流提交请求失败。").WithCause(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/prompt", bytes.NewReader(rawPayload))
	if err != nil {
		return Ack{}, apperr.New(apperr.CodeInternalError, "构造 /prompt 请求失败。").WithCause(err)
	}
	if err := c.attachHeaders(req); err != nil {
		return Ack{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Ack{}, apperr.New(apperr.CodeSubmissionUnknown, "提交 /prompt 后连接中断或未收到响应，请核对原任务队列与历史，禁止自动重投。")
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if readErr != nil {
		return Ack{}, apperr.New(apperr.CodeSubmissionUnknown, "读取 /prompt 响应中断，提交结果不明，请核对原任务。")
	}

	// Gateway redirects or 401/403 Access blocks before reaching origin
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400) {
		return Ack{}, apperr.New(apperr.CodeAuthRequired, "POST /prompt 被鉴权网关拦截或重定向，请检查 Access 配置。")
	}

	// Explicit ComfyUI prompt validation failure (HTTP 400 / 422)
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		reason := extractSanitizedRejection(respBody)
		return Ack{}, apperr.New(apperr.CodeSubmissionRejected, fmt.Sprintf("ComfyUI 拒绝了工作流请求: %s", reason))
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Ack{}, apperr.New(apperr.CodeSubmissionUnknown, fmt.Sprintf("POST /prompt 返回异常状态码 HTTP %d，结果不明，请先核对远端队列。", resp.StatusCode))
	}

	if looksLikeHTML(resp, respBody) {
		return Ack{}, apperr.New(apperr.CodeAuthRequired, "POST /prompt 收到 HTML 登录页，请检查网关鉴权策略。")
	}

	var ackObj struct {
		PromptID string `json:"prompt_id"`
	}
	if err := json.Unmarshal(respBody, &ackObj); err != nil || strings.TrimSpace(ackObj.PromptID) == "" {
		return Ack{}, apperr.New(apperr.CodeSubmissionUnknown, "POST /prompt 响应缺少有效的 prompt_id，请核对原任务。")
	}
	return Ack{PromptID: ackObj.PromptID}, nil
}

// History queries GET /history/{prompt_id}. The boolean indicates whether promptID is present in history.
func (c *Client) History(ctx context.Context, promptID string) (HistoryEntry, bool, error) {
	escaped := url.PathEscape(promptID)
	body, err := c.doReadOnlyJSON(ctx, "/history/"+escaped, apperr.CodeReadFailed)
	if err != nil {
		return HistoryEntry{}, false, err
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return HistoryEntry{}, false, apperr.NewRetryableRead(apperr.CodeReadFailed, "解析 /history 响应失败。")
	}
	rawEntry, found := top[promptID]
	if !found {
		return HistoryEntry{}, false, nil
	}

	var parsed struct {
		Status struct {
			StatusStr string          `json:"status_str"`
			Completed *bool           `json:"completed"`
			Messages  [][]interface{} `json:"messages"`
		} `json:"status"`
		Outputs map[string]map[string]json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(rawEntry, &parsed); err != nil {
		return HistoryEntry{}, false, apperr.NewRetryableRead(apperr.CodeReadFailed, "解析任务历史条目失败。")
	}

	failed := strings.EqualFold(parsed.Status.StatusStr, "error")
	for _, msg := range parsed.Status.Messages {
		if len(msg) > 0 {
			if tag, ok := msg[0].(string); ok {
				if tag == "execution_error" || tag == "execution_interrupted" {
					failed = true
				}
			}
		}
	}

	completed := false
	if parsed.Status.Completed != nil && *parsed.Status.Completed {
		completed = true
	}
	if strings.EqualFold(parsed.Status.StatusStr, "success") {
		completed = true
	}
	if !failed && !completed && parsed.Outputs != nil && parsed.Status.StatusStr == "" && parsed.Status.Completed == nil {
		completed = true
	}

	outputs := extractFormalOutputs(parsed.Outputs)
	return HistoryEntry{
		Completed: completed && !failed,
		Failed:    failed,
		Outputs:   outputs,
	}, true, nil
}

func extractFormalOutputs(nodeOutputs map[string]map[string]json.RawMessage) []store.RemoteOutputRef {
	if len(nodeOutputs) == 0 {
		return nil
	}
	nodeIDs := make([]string, 0, len(nodeOutputs))
	for nid := range nodeOutputs {
		nodeIDs = append(nodeIDs, nid)
	}
	sort.Strings(nodeIDs)

	seen := make(map[string]bool)
	var out []store.RemoteOutputRef

	for _, nid := range nodeIDs {
		buckets := nodeOutputs[nid]
		for _, kind := range []string{"images", "gifs", "videos"} {
			rawArr, exists := buckets[kind]
			if !exists {
				continue
			}
			var items []struct {
				Filename  string `json:"filename"`
				Subfolder string `json:"subfolder"`
				Type      string `json:"type"`
			}
			if err := json.Unmarshal(rawArr, &items); err != nil {
				continue
			}
			for _, it := range items {
				if strings.TrimSpace(it.Filename) == "" {
					continue
				}
				typ := it.Type
				if typ == "" {
					typ = "output"
				}
				// Strictly keep only formal "output" artifacts, excluding "temp" previews and "input".
				if typ != "output" {
					continue
				}
				ref := store.RemoteOutputRef{
					Filename:  it.Filename,
					Subfolder: it.Subfolder,
					Type:      "output",
				}
				loc := ref.Locator()
				if !seen[loc] {
					seen[loc] = true
					out = append(out, ref)
				}
			}
		}
	}
	return out
}

// Queue queries GET /queue and extracts running and pending prompt IDs.
func (c *Client) Queue(ctx context.Context) (QueueSnapshot, error) {
	body, err := c.doReadOnlyJSON(ctx, "/queue", apperr.CodeReadFailed)
	if err != nil {
		return QueueSnapshot{}, err
	}
	var payload struct {
		Running []json.RawMessage `json:"queue_running"`
		Pending []json.RawMessage `json:"queue_pending"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return QueueSnapshot{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "解析 /queue 响应失败。")
	}
	return QueueSnapshot{
		Running: parseQueueIDs(payload.Running),
		Pending: parseQueueIDs(payload.Pending),
	}, nil
}

func parseQueueIDs(entries []json.RawMessage) map[string]bool {
	res := make(map[string]bool, len(entries))
	for _, raw := range entries {
		var arr []any
		if err := json.Unmarshal(raw, &arr); err == nil && len(arr) >= 2 {
			if pid, ok := arr[1].(string); ok && pid != "" {
				res[pid] = true
				continue
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err == nil {
			if pid, ok := obj["prompt_id"].(string); ok && pid != "" {
				res[pid] = true
			}
		}
	}
	return res
}

// Download streams a formal output artifact from GET /view into dst.
func (c *Client) Download(ctx context.Context, ref store.RemoteOutputRef, dst io.Writer) error {
	q := url.Values{}
	q.Set("filename", ref.Filename)
	q.Set("type", "output")
	if ref.Subfolder != "" {
		q.Set("subfolder", ref.Subfolder)
	}
	endpoint := c.baseURL + "/view?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return apperr.New(apperr.CodeInternalError, "构造 /view 下载请求失败。").WithCause(err)
	}
	id, sec, err := c.CheckAuthReady()
	if err != nil {
		return err
	}
	if c.authMode == "cloudflare" {
		req.Header.Set("CF-Access-Client-Id", id)
		req.Header.Set("CF-Access-Client-Secret", sec)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if isInterrupted(ctx, err) {
			return apperr.New(apperr.CodeInterrupted, "下载操作已中断。")
		}
		return apperr.NewRetryableRead(apperr.CodeReadFailed, "下载远端成品连接失败。")
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400) {
		return apperr.New(apperr.CodeAuthRequired, "下载成品时被网关拦截或跳转，请检查 Access 认证。")
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return apperr.New(apperr.CodeAuthRequired, "下载成品时收到 HTML 登录页，请检查 Access 认证。")
	}
	if resp.StatusCode != http.StatusOK {
		return apperr.NewRetryableRead(apperr.CodeReadFailed, fmt.Sprintf("下载成品失败 (HTTP %d)。", resp.StatusCode))
	}

	if _, err := io.Copy(dst, resp.Body); err != nil {
		if isInterrupted(ctx, err) {
			return apperr.New(apperr.CodeInterrupted, "下载操作已中断。")
		}
		return apperr.NewRetryableRead(apperr.CodeReadFailed, "流式读取远端成品中断。")
	}
	return nil
}

func (c *Client) doReadOnlyJSON(ctx context.Context, route string, failCode string) ([]byte, error) {
	var lastErr error
	// Bounded read-only backoff (2 attempts max for transient read hiccups).
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+route, nil)
		if err != nil {
			return nil, apperr.New(apperr.CodeInternalError, "构造 HTTP 查询失败。").WithCause(err)
		}
		if err := c.attachHeaders(req); err != nil {
			return nil, err
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if isInterrupted(ctx, err) {
				return nil, apperr.New(apperr.CodeInterrupted, "查询已中断。")
			}
			lastErr = apperr.NewRetryableRead(failCode, "无法连接 ComfyUI HTTP 服务。")
		} else {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONReadBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				if isInterrupted(ctx, readErr) {
					return nil, apperr.New(apperr.CodeInterrupted, "查询已中断。")
				}
				lastErr = apperr.NewRetryableRead(failCode, "读取 ComfyUI HTTP 响应失败。")
			} else if int64(len(body)) > maxJSONReadBytes {
				return nil, apperr.New(failCode, "服务端响应体积超出安全上限。")
			} else if authErr := checkAuthOrHTML(resp, body); authErr != nil {
				return nil, authErr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return body, nil
			} else {
				lastErr = apperr.NewRetryableRead(failCode, fmt.Sprintf("ComfyUI 查询返回异常状态码 HTTP %d。", resp.StatusCode))
			}
		}

		if attempt == 0 {
			select {
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.Canceled) {
					return nil, apperr.New(apperr.CodeInterrupted, "查询已中断。")
				}
				return nil, lastErr
			case <-time.After(80 * time.Millisecond):
			}
		}
	}
	return nil, lastErr
}

func checkAuthOrHTML(resp *http.Response, body []byte) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400) {
		return apperr.New(apperr.CodeAuthRequired, fmt.Sprintf("服务端要求认证或发生跳转 (HTTP %d)，请检查 Access 配置。", resp.StatusCode))
	}
	if looksLikeHTML(resp, body) {
		return apperr.New(apperr.CodeAuthRequired, "服务端返回 HTML 页面而非 JSON 接口响应，请检查网关与鉴权策略。")
	}
	return nil
}

func looksLikeHTML(resp *http.Response, body []byte) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/html") {
		return true
	}
	trimmed := strings.ToLower(string(bytes.TrimSpace(body[:minInt(len(body), 128)])))
	return strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html")
}

func extractSanitizedRejection(body []byte) string {
	var parsed struct {
		Error      any            `json:"error"`
		NodeErrors map[string]any `json:"node_errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "invalid_prompt"
	}
	var parts []string
	if errMap, ok := parsed.Error.(map[string]any); ok {
		if t, ok := errMap["type"].(string); ok && t != "" {
			parts = append(parts, t)
		}
	}
	if len(parsed.NodeErrors) > 0 {
		nids := make([]string, 0, len(parsed.NodeErrors))
		for k := range parsed.NodeErrors {
			nids = append(nids, k)
		}
		sort.Strings(nids)
		parts = append(parts, "nodes="+strings.Join(nids, ","))
	}
	if len(parts) == 0 {
		return "validation_failed"
	}
	return strings.Join(parts, "; ")
}

func isInterrupted(ctx context.Context, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ResolveAutoGPU determines "l4" or "a100" (>= 70 GiB) from /system_stats devices,
// returning GPU_SELECTION_REQUIRED (exit 4) on smaller A100s, unknown GPUs, or mixed tiers.
func ResolveAutoGPU(stats Stats) (string, error) {
	if len(stats.Devices) == 0 {
		return "", apperr.New(apperr.CodeGPUSelectionRequired, "远端 /system_stats 未报告可用 GPU 设备，请显式指定 Profile 档位。")
	}

	detectedTier := ""
	for _, dev := range stats.Devices {
		tier, err := classifyDevice(dev)
		if err != nil {
			return "", err
		}
		if detectedTier == "" {
			detectedTier = tier
		} else if detectedTier != tier {
			return "", apperr.New(apperr.CodeGPUSelectionRequired, "远端存在多种不同档位的 GPU 设备，请显式指定目标 Profile。")
		}
	}
	if detectedTier == "" {
		return "", apperr.New(apperr.CodeGPUSelectionRequired, "无法自动判定远端 GPU 档位，请显式选择 l4 或 a100 Profile。")
	}
	return detectedTier, nil
}

func classifyDevice(dev DeviceStats) (string, error) {
	upper := strings.ToUpper(dev.Name)
	if containsModelToken(upper, "A100") {
		if dev.VRAMTotal >= a100MinVRAMBytes {
			return "a100", nil
		}
		return "", apperr.New(apperr.CodeGPUSelectionRequired, "检测到显存低于 70 GiB 的 A100 设备，请显式选择低配 (l4) Profile。")
	}
	if containsModelToken(upper, "L4") {
		return "l4", nil
	}
	return "", apperr.New(apperr.CodeGPUSelectionRequired, "远端显卡型号不在首版自动识别列表 (仅识别 L4 与 ≥70 GiB A100)，请显式指定档位。")
}

func containsModelToken(upperName, token string) bool {
	idx := 0
	for {
		pos := strings.Index(upperName[idx:], token)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(token)
		leftOK := start == 0 || !isAlphaNum(upperName[start-1])
		rightOK := end == len(upperName) || !isAlphaNum(upperName[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isAlphaNum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
