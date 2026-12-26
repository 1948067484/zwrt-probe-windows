package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// NewBoardOptions describes a "brand-new board -> checkup (/production) U-Boot"
// cloud build request dispatched through .github/workflows/build-from-probe.yml.
type NewBoardOptions struct {
	Vendor       string
	Model        string
	Edition      string // probe (default) | prod | both
	MDIOBus      string // "0" | "1"
	OverrideJSON string // optional raw override JSON
	Repo         string // owner/name
	Ref          string // branch, default main
	WorkflowFile string // default build-from-probe.yml
	ArtifactsDir string // local directory for downloaded artifacts
	PollInterval time.Duration
	RunTimeout   time.Duration
	ArtifactWait time.Duration
	MaxZipBytes  int64
	Progress     func(string)
}

var (
	vendorRe = regexp.MustCompile(`^[a-z0-9]+$`)
	modelRe  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// ValidateNewBoardFields checks the same naming rules as probe_to_uboot.py.
func ValidateNewBoardFields(vendor, model, edition, mdioBus string) error {
	v, m := strings.ToLower(strings.TrimSpace(vendor)), strings.ToLower(strings.TrimSpace(model))
	if !vendorRe.MatchString(v) {
		return fmt.Errorf("厂商标识 %q 非法：只能用小写字母/数字（如 acme）", vendor)
	}
	if !modelRe.MatchString(m) {
		return fmt.Errorf("型号标识 %q 非法：只能用小写字母/数字/连字符（如 x1 或 f7615v3）", model)
	}
	if edition == "" {
		edition = "probe"
	}
	if edition != "probe" && edition != "prod" && edition != "both" {
		return fmt.Errorf("edition 必须是 probe/prod/both，当前 %q", edition)
	}
	if mdioBus == "" {
		mdioBus = "0"
	}
	if mdioBus != "0" && mdioBus != "1" {
		return fmt.Errorf("MDIO 总线只能是 0 或 1，当前 %q", mdioBus)
	}
	return nil
}

// BuildWorkflowInputs builds the workflow_dispatch inputs for build-from-probe.yml.
// probeBlock is the complete CRC32-verified "=== ZWRT-PROBE-BEGIN v1 ===" ...
// "=== ZWRT-PROBE-END ... ===" block captured by the probe flow.
func BuildWorkflowInputs(opts NewBoardOptions, probeBlock string) (map[string]string, error) {
	edition := strings.ToLower(strings.TrimSpace(opts.Edition))
	if edition == "" {
		edition = "probe"
	}
	mdio := strings.TrimSpace(opts.MDIOBus)
	if mdio == "" {
		mdio = "0"
	}
	if err := ValidateNewBoardFields(opts.Vendor, opts.Model, edition, mdio); err != nil {
		return nil, err
	}
	block := strings.TrimSpace(probeBlock)
	if !strings.Contains(block, "=== ZWRT-PROBE-BEGIN v1 ===") || !strings.Contains(block, "=== ZWRT-PROBE-END ") {
		return nil, errors.New("没有可用的 zwrtprobe 采集块：请先完成一次 CRC32 校验通过的探针采集")
	}
	// Keep the block normalized to LF; the workflow/parse script re-verifies CRC32.
	block = strings.ReplaceAll(block, "\r\n", "\n")
	in := map[string]string{
		"vendor":        strings.ToLower(strings.TrimSpace(opts.Vendor)),
		"model":         strings.ToLower(strings.TrimSpace(opts.Model)),
		"probe_log_b64": base64.StdEncoding.EncodeToString([]byte(block + "\n")),
		"edition":       edition,
		"mdio_bus":      mdio,
	}
	if s := strings.TrimSpace(opts.OverrideJSON); s != "" {
		if !json.Valid([]byte(s)) {
			return nil, errors.New("overrides JSON 格式非法，无法解析")
		}
		in["override_json_b64"] = base64.StdEncoding.EncodeToString([]byte(s))
	}
	return in, nil
}

// WorkflowRun is the subset of GitHub Actions run fields we need.
type WorkflowRun struct {
	ID           int64     `json:"id"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	HTMLURL      string    `json:"html_url"`
	RunNumber    int       `json:"run_number"`
	CreatedAt    time.Time `json:"created_at"`
	Event        string    `json:"event"`
	DisplayTitle string    `json:"display_title"`
}

// WorkflowArtifact is the subset of GitHub Actions artifact fields we need.
type WorkflowArtifact struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	SizeInBytes int64     `json:"size_in_bytes"`
	Expired     bool      `json:"expired"`
	CreatedAt   time.Time `json:"created_at"`
}

// NewBoardBuildResult summarizes a cloud build run.
type NewBoardBuildResult struct {
	RunID        int64
	RunURL       string
	Conclusion   string
	ArtifactName string
	DestDir      string
	Files        []string
	UIMG         string
	Report       string
}

// GitHubClient is a minimal GitHub REST client for Actions workflow_dispatch.
type GitHubClient struct {
	BaseURL string // default https://api.github.com
	Token   string
	HTTP    *http.Client
}

func (c *GitHubClient) baseURL() string {
	if strings.TrimSpace(c.BaseURL) != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return "https://api.github.com"
}

func (c *GitHubClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (c *GitHubClient) do(ctx context.Context, method, path string, body any, out any) (*http.Response, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, rdr)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "zwrt-probe-launcher")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(c.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.Token))
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ge struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &ge)
		if ge.Message == "" {
			ge.Message = strings.TrimSpace(string(data))
			if len(ge.Message) > 200 {
				ge.Message = ge.Message[:200]
			}
		}
		return resp, data, fmt.Errorf("GitHub API %s %s -> HTTP %d: %s", method, path, resp.StatusCode, ge.Message)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp, data, fmt.Errorf("GitHub API 响应解析失败: %w", err)
		}
	}
	return resp, data, nil
}

func repoPath(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("GitHub 仓库格式应为 owner/repo，当前 %q", repo)
	}
	return url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1]), nil
}

// DispatchWorkflow triggers workflow_dispatch for the given workflow file.
func (c *GitHubClient) DispatchWorkflow(ctx context.Context, repo, workflowFile, ref string, inputs map[string]string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	if strings.TrimSpace(workflowFile) == "" {
		workflowFile = "build-from-probe.yml"
	}
	if strings.TrimSpace(ref) == "" {
		ref = "main"
	}
	// workflow_dispatch inputs must all be strings.
	payload := map[string]any{
		"ref":    ref,
		"inputs": inputs,
	}
	_, _, err = c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/actions/workflows/%s/dispatches", rp, url.PathEscape(workflowFile)),
		payload, nil)
	return err
}

// ListWorkflowRuns lists recent runs of one workflow (newest first).
func (c *GitHubClient) ListWorkflowRuns(ctx context.Context, repo, workflowFile string) ([]WorkflowRun, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(workflowFile) == "" {
		workflowFile = "build-from-probe.yml"
	}
	var out struct {
		WorkflowRuns []WorkflowRun `json:"workflow_runs"`
	}
	_, _, err = c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?event=workflow_dispatch&per_page=30", rp, url.PathEscape(workflowFile)),
		nil, &out)
	return out.WorkflowRuns, err
}

// GetWorkflowRun fetches one run.
func (c *GitHubClient) GetWorkflowRun(ctx context.Context, repo string, runID int64) (*WorkflowRun, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var out WorkflowRun
	_, _, err = c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/runs/%d", rp, runID), nil, &out)
	return &out, err
}

// ListRunArtifacts lists artifacts produced by one run.
func (c *GitHubClient) ListRunArtifacts(ctx context.Context, repo string, runID int64) ([]WorkflowArtifact, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var out struct {
		Artifacts []WorkflowArtifact `json:"artifacts"`
	}
	_, _, err = c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/runs/%d/artifacts", rp, runID), nil, &out)
	return out.Artifacts, err
}

// WaitDispatchedRun waits until the run created by a dispatch appears and finishes.
// GitHub's dispatch API returns no run id, so the run is matched by created_at
// >= dispatchedAt-15s (small clock skew allowance).
func (c *GitHubClient) WaitDispatchedRun(ctx context.Context, repo, workflowFile string, dispatchedAt time.Time,
	poll, timeout time.Duration, progress func(string)) (*WorkflowRun, error) {
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var runID int64
	started := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, errors.New("等待 GitHub Actions 运行超时")
		}
		if runID == 0 {
			runs, err := c.ListWorkflowRuns(ctx, repo, workflowFile)
			if err != nil {
				return nil, err
			}
			var best *WorkflowRun
			for i := range runs {
				r := &runs[i]
				if r.CreatedAt.Before(dispatchedAt.Add(-15 * time.Second)) {
					continue
				}
				if best == nil || r.CreatedAt.Before(best.CreatedAt) || (r.CreatedAt.Equal(best.CreatedAt) && r.ID < best.ID) {
					best = r
				}
			}
			if best != nil {
				runID = best.ID
				if progress != nil {
					progress(fmt.Sprintf("已找到运行 #%d（ID %d）：%s", best.RunNumber, best.ID, best.HTMLURL))
				}
			} else if progress != nil {
				progress("已触发云编译，等待 GitHub 创建运行记录…")
			}
		}
		if runID != 0 {
			run, err := c.GetWorkflowRun(ctx, repo, runID)
			if err != nil {
				return nil, err
			}
			if progress != nil && !started {
				progress(fmt.Sprintf("云编译状态：%s", run.Status))
				started = true
			}
			if run.Status == "completed" {
				return run, nil
			}
			if progress != nil {
				progress(fmt.Sprintf("云编译状态：%s（%s）", run.Status, run.HTMLURL))
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// DownloadArtifact downloads an artifact zip and extracts it to destDir.
func (c *GitHubClient) DownloadArtifact(ctx context.Context, repo string, artifactID int64, destDir string, maxBytes int64) ([]string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = 256 << 20
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/actions/artifacts/%d/zip", c.baseURL(), rp, artifactID), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "zwrt-probe-launcher")
	if strings.TrimSpace(c.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.Token))
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("下载 artifact 失败：HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("artifact 超过大小上限 %d 字节", maxBytes)
	}
	return ExtractZip(data, destDir, maxBytes)
}

// ExtractZip extracts a zip archive safely (no path traversal, bounded size).
func ExtractZip(data []byte, destDir string, maxTotal int64) ([]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("artifact 不是有效 zip：%w", err)
	}
	if maxTotal <= 0 {
		maxTotal = 256 << 20
	}
	destAbs, err := filepath.Abs(destDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(destAbs, 0755); err != nil {
		return nil, err
	}
	var total int64
	var files []string
	for _, f := range zr.File {
		name := filepath.Clean(strings.TrimPrefix(filepath.ToSlash(f.Name), "./"))
		if name == "." || name == "" {
			continue
		}
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "..") || strings.Contains(name, "../") {
			return nil, fmt.Errorf("压缩包内路径非法（拒绝解压）：%q", f.Name)
		}
		target := filepath.Join(destAbs, filepath.FromSlash(name))
		if !strings.HasPrefix(target, destAbs+string(os.PathSeparator)) && target != destAbs {
			return nil, fmt.Errorf("压缩包内路径越界（拒绝解压）：%q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return nil, err
			}
			continue
		}
		if f.UncompressedSize64 > uint64(maxTotal) {
			return nil, fmt.Errorf("压缩包内文件过大：%s (%d 字节)", f.Name, f.UncompressedSize64)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			rc.Close()
			return nil, err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return nil, err
		}
		n, err := io.Copy(out, io.LimitReader(rc, maxTotal-total+1))
		out.Close()
		rc.Close()
		if err != nil {
			return nil, err
		}
		total += n
		if total > maxTotal {
			return nil, fmt.Errorf("压缩包解压总大小超过上限 %d 字节", maxTotal)
		}
		files = append(files, target)
	}
	return files, nil
}

// BuildNewBoardFromProbe runs the whole pipeline: dispatch -> wait -> download artifact.
func (c *GitHubClient) BuildNewBoardFromProbe(ctx context.Context, opts NewBoardOptions, probeBlock string) (*NewBoardBuildResult, error) {
	progress := opts.Progress
	if progress == nil {
		progress = func(string) {}
	}
	inputs, err := BuildWorkflowInputs(opts, probeBlock)
	if err != nil {
		return nil, err
	}
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = "1948067484/zwrt-uboot"
	}
	ref := strings.TrimSpace(opts.Ref)
	if ref == "" {
		ref = "main"
	}
	wf := strings.TrimSpace(opts.WorkflowFile)
	if wf == "" {
		wf = "build-from-probe.yml"
	}
	progress(fmt.Sprintf("触发 GitHub Actions 云编译：%s @ %s（build-from-probe.yml，机型 %s/%s，edition=%s）…",
		repo, ref, inputs["vendor"], inputs["model"], inputs["edition"]))
	dispatchedAt := time.Now()
	if err := c.DispatchWorkflow(ctx, repo, wf, ref, inputs); err != nil {
		return nil, err
	}
	progress("workflow_dispatch 已提交，等待运行启动…")
	run, err := c.WaitDispatchedRun(ctx, repo, wf, dispatchedAt, opts.PollInterval, opts.RunTimeout, progress)
	if err != nil {
		return nil, err
	}
	res := &NewBoardBuildResult{RunID: run.ID, RunURL: run.HTMLURL, Conclusion: run.Conclusion}
	if run.Conclusion != "success" {
		return res, fmt.Errorf("云编译未成功：conclusion=%s（%s）", run.Conclusion, run.HTMLURL)
	}
	progress("云编译完成，查找 artifact…")
	wait := opts.ArtifactWait
	if wait <= 0 {
		wait = time.Minute
	}
	prefix := fmt.Sprintf("zwrt-newboard-%s-%s-", inputs["vendor"], inputs["model"])
	var art *WorkflowArtifact
	artDeadline := time.Now().Add(wait)
	for {
		arts, err := c.ListRunArtifacts(ctx, repo, run.ID)
		if err != nil {
			return res, err
		}
		for i := range arts {
			a := &arts[i]
			if strings.HasPrefix(a.Name, prefix) && !a.Expired {
				art = a
				break
			}
		}
		if art != nil || time.Now().After(artDeadline) {
			break
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	if art == nil {
		return res, fmt.Errorf("运行成功但未找到 artifact（前缀 %q）", prefix)
	}
	res.ArtifactName = art.Name
	if progress != nil {
		progress(fmt.Sprintf("下载 artifact：%s（%.1f KiB）…", art.Name, float64(art.SizeInBytes)/1024))
	}
	dest := strings.TrimSpace(opts.ArtifactsDir)
	if dest == "" {
		dest = filepath.Join(".", "build", inputs["vendor"]+"-"+inputs["model"])
	}
	files, err := c.DownloadArtifact(ctx, repo, art.ID, dest, opts.MaxZipBytes)
	if err != nil {
		return res, err
	}
	res.DestDir = dest
	res.Files = files
	for _, f := range files {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".uimg":
			if res.UIMG == "" {
				res.UIMG = f
			}
		case ".json":
			if strings.HasSuffix(f, "probe-to-uboot-report.json") {
				res.Report = f
			}
		}
	}
	progress(fmt.Sprintf("完成：%d 个产物已保存到 %s", len(files), dest))
	return res, nil
}
