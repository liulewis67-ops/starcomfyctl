package drive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/backend"
	"starcomfyctl/internal/media"
	"starcomfyctl/internal/store"
)

// Backend implements backend.Backend over a mounted Google Drive Hub directory.
type Backend struct {
	hubPath string
}

// New creates a Drive file-handoff backend rooted at hubPath.
func New(hubPath string) *Backend {
	return &Backend{hubPath: filepath.Clean(hubPath)}
}

type requestV2 struct {
	ImageCount int    `json:"image_count"`
	Workflow   string `json:"workflow"`
	Prompt     string `json:"prompt"`
	Negative   string `json:"negative"`
	Seed       int64  `json:"seed"`
}

// CheckHubReady performs a read-only check that hub, hub/inbox, and hub/output exist and are directories.
func (b *Backend) CheckHubReady() error {
	info, err := os.Stat(b.hubPath)
	if err != nil || !info.IsDir() {
		return apperr.NewRetryableRead(apperr.CodeBackendUnavailable, "本机 Drive Hub 目录不存在或未挂载。")
	}
	for _, sub := range []string{"inbox", "output"} {
		subInfo, subErr := os.Stat(filepath.Join(b.hubPath, sub))
		if subErr != nil || !subInfo.IsDir() {
			return apperr.NewRetryableRead(apperr.CodeBackendUnavailable, fmt.Sprintf("Drive Hub 缺少 %s 子目录。", sub))
		}
	}
	return nil
}

// Submit converts reference images to EXIF-transposed RGB PNGs (input.png, input2.png, input3.png)
// and atomically publishes request.json last inside hub/inbox/<job_id>/.
func (b *Backend) Submit(ctx context.Context, req backend.SubmitRequest) (backend.SubmitReceipt, error) {
	if !req.Workflow.BuiltIn {
		return backend.SubmitReceipt{}, apperr.New(apperr.CodeUnsupportedCapability, "Drive 后端仅支持内置的 12 套预设工作流。")
	}
	hubInfo, err := os.Stat(b.hubPath)
	if err != nil || !hubInfo.IsDir() {
		return backend.SubmitReceipt{}, apperr.New(apperr.CodeBackendUnavailable, "Drive Hub 目录不可用，无法写入任务。")
	}

	inboxJobDir := filepath.Join(b.hubPath, "inbox", req.JobID)
	if err := os.MkdirAll(inboxJobDir, 0o755); err != nil {
		return backend.SubmitReceipt{}, apperr.New(apperr.CodeBackendUnavailable, "无法在 Drive Hub inbox 下创建任务目录。").WithCause(err)
	}

	// Write input.png, input2.png, input3.png in exact argument order BEFORE publishing request.json.
	for i, img := range req.Images {
		select {
		case <-ctx.Done():
			return backend.SubmitReceipt{}, apperr.New(apperr.CodeInterrupted, "写入 Drive 素材被中断。")
		default:
		}
		pngBytes, encErr := media.EncodeNormalizedRGBPNG(img)
		if encErr != nil {
			return backend.SubmitReceipt{}, encErr
		}
		fname := "input.png"
		if i > 0 {
			fname = fmt.Sprintf("input%d.png", i+1)
		}
		if wErr := media.WriteFileAtomic(filepath.Join(inboxJobDir, fname), pngBytes, 0o600); wErr != nil {
			return backend.SubmitReceipt{}, apperr.New(apperr.CodeBackendUnavailable, fmt.Sprintf("写入 Drive 参考图 %s 失败。", fname)).WithCause(wErr)
		}
	}

	seedVal := int64(0)
	if req.Seed != nil {
		seedVal = *req.Seed
	}
	negVal := ""
	if req.HasNegative {
		negVal = req.Negative
	}

	payload := requestV2{
		ImageCount: len(req.Images),
		Workflow:   req.Workflow.Name,
		Prompt:     req.Prompt,
		Negative:   negVal,
		Seed:       seedVal,
	}
	rawJSON, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return backend.SubmitReceipt{}, apperr.New(apperr.CodeInternalError, "序列化 Drive request.json 失败。").WithCause(err)
	}
	rawJSON = append(rawJSON, '\n')

	reqPath := filepath.Join(inboxJobDir, "request.json")
	if err := media.WriteFileAtomic(reqPath, rawJSON, 0o600); err != nil {
		// Check whether request.json ended up on disk despite an error.
		if _, stErr := os.Stat(reqPath); stErr == nil {
			return backend.SubmitReceipt{}, apperr.New(apperr.CodeSubmissionUnknown, "发布 Drive request.json 时返回异常，请核对 inbox 目录。")
		}
		return backend.SubmitReceipt{}, apperr.New(apperr.CodeBackendUnavailable, "发布 Drive request.json 失败。").WithCause(err)
	}

	return backend.SubmitReceipt{
		Status: store.StatusStaged,
	}, nil
}

type discoveredMedia struct {
	relLocator string
	realPath   string
	safeName   string
	size       int64
}

// Observe inspects hub/output/<job_id>/ using a two-pass size-stability and media-header check.
func (b *Backend) Observe(ctx context.Context, job *store.JobRecord) (backend.Observation, error) {
	hubInfo, err := os.Stat(b.hubPath)
	if err != nil || !hubInfo.IsDir() {
		return backend.Observation{}, apperr.NewRetryableRead(apperr.CodeBackendUnavailable, "Drive Hub 目录不可用或未挂载。")
	}

	files, outExists, err := b.discoverStableOutputs(ctx, job.JobID)
	if err != nil {
		return backend.Observation{}, err
	}
	if len(files) > 0 {
		return backend.Observation{
			Status:     store.StatusAvailable,
			MediaCount: len(files),
			Reason:     "drive_stable_media_found",
		}, nil
	}

	if !outExists && job.Status == store.StatusAvailable {
		return backend.Observation{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "Drive 输出目录不可读或尚未同步就绪。")
	}

	// Crash recovery when process exited during SUBMITTING: check if request.json was fully published.
	if job.Status == store.StatusSubmitting {
		reqFile := filepath.Join(b.hubPath, "inbox", job.JobID, "request.json")
		if raw, rErr := os.ReadFile(reqFile); rErr == nil {
			var parsed requestV2
			if json.Unmarshal(raw, &parsed) == nil && parsed.Workflow != "" {
				return backend.Observation{
					Status:     store.StatusStaged,
					MediaCount: 0,
					Reason:     "recovered_staged_request",
				}, nil
			}
		}
		return backend.Observation{
			Status: store.StatusUnknown,
			Reason: "incomplete_drive_submission",
		}, nil
	}

	if job.Status == store.StatusUnknown {
		return backend.Observation{
			Status: store.StatusUnknown,
			Reason: "drive_unknown_preserved",
		}, nil
	}

	return backend.Observation{
		Status:     store.StatusStaged,
		MediaCount: 0,
		Reason:     "awaiting_notebook_output",
	}, nil
}

func (b *Backend) discoverStableOutputs(ctx context.Context, jobID string) ([]discoveredMedia, bool, error) {
	outDir := filepath.Join(b.hubPath, "output", jobID)
	info, err := os.Stat(outDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, apperr.NewRetryableRead(apperr.CodeReadFailed, "无法访问 Drive 任务输出目录。").WithCause(err)
	}
	if !info.IsDir() {
		return nil, false, apperr.NewRetryableRead(apperr.CodeReadFailed, "Drive 任务输出路径不是目录。")
	}

	realOutDir, err := media.EvalRealPath(outDir)
	if err != nil {
		return nil, true, apperr.NewRetryableRead(apperr.CodeReadFailed, "无法解析 Drive 输出目录真实路径。").WithCause(err)
	}

	// Pass 1: enumerate candidate regular files and record initial byte size.
	type pass1Item struct {
		rel      string
		realPath string
		safeName string
		size1    int64
	}
	var candidates []pass1Item

	walkErr := filepath.WalkDir(realOutDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if p == realOutDir {
			return nil
		}
		name := d.Name()
		if media.IsTempOrIgnoredFilename(name) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Reject symlinks/junctions inside Drive output folder to prevent symlink exfiltration.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		realFile, rErr := media.EvalRealPath(p)
		if rErr != nil || !media.IsWithinDir(realOutDir, realFile) {
			return nil
		}
		fi, sErr := d.Info()
		if sErr != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
			return nil
		}
		safeName, vErr := media.ValidateSafeFilename(name)
		if vErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(realOutDir, realFile)
		if relErr != nil {
			return nil
		}
		candidates = append(candidates, pass1Item{
			rel:      filepath.ToSlash(rel),
			realPath: realFile,
			safeName: safeName,
			size1:    fi.Size(),
		})
		return nil
	})
	if walkErr != nil {
		return nil, true, apperr.NewRetryableRead(apperr.CodeReadFailed, "扫描 Drive 输出目录失败。").WithCause(walkErr)
	}
	if len(candidates) == 0 {
		return nil, true, nil
	}

	// Brief pause before second observation to verify file sync size stability.
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, true, apperr.New(apperr.CodeInterrupted, "观察 Drive 输出已中断。")
		}
		return nil, true, apperr.NewRetryableRead(apperr.CodeReadFailed, "观察 Drive 输出超时。")
	case <-time.After(60 * time.Millisecond):
	}

	// Pass 2: verify size unchanged and header is valid readable media.
	var stable []discoveredMedia
	for _, c := range candidates {
		fi2, sErr := os.Stat(c.realPath)
		if sErr != nil || !fi2.Mode().IsRegular() || fi2.Size() != c.size1 {
			continue
		}
		f, oErr := os.Open(c.realPath)
		if oErr != nil {
			continue
		}
		var hdr [32]byte
		n, _ := io.ReadFull(f, hdr[:])
		_ = f.Close()
		if n < 4 || !media.IsValidMediaHeader(hdr[:n], c.safeName) {
			continue
		}
		stable = append(stable, discoveredMedia{
			relLocator: "drive:" + c.rel,
			realPath:   c.realPath,
			safeName:   c.safeName,
			size:       fi2.Size(),
		})
	}

	sort.Slice(stable, func(i, j int) bool {
		return stable[i].relLocator < stable[j].relLocator
	})
	return stable, true, nil
}

// Fetch copies all currently stable Drive media files into dstDir using atomic temp files and SHA-256 verification.
func (b *Backend) Fetch(ctx context.Context, job *store.JobRecord, dstDir string, st *store.Store) ([]backend.ArtifactWire, error) {
	files, _, err := b.discoverStableOutputs(ctx, job.JobID)
	if err != nil {
		return nil, apperr.As(err).WithJobID(job.JobID)
	}
	if len(files) == 0 {
		return nil, apperr.New(apperr.CodeNotReady, "Drive 输出目录尚无稳定可读的媒体成品。").WithJobID(job.JobID)
	}

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "无法创建本地输出目录。").WithCause(err).WithJobID(job.JobID)
	}

	results := make([]backend.ArtifactWire, 0, len(files))
	claimedNames := make(map[string]string, len(files))

	for _, item := range files {
		select {
		case <-ctx.Done():
			return nil, apperr.New(apperr.CodeInterrupted, "取回 Drive 成品被中断。").WithJobID(job.JobID)
		default:
		}

		targetPath := filepath.Join(dstDir, item.safeName)
		artifact, copyErr := b.copyAndPublishOne(ctx, job.JobID, item, dstDir, targetPath, claimedNames, st)
		if copyErr != nil {
			return nil, copyErr
		}
		claimedNames[item.safeName] = artifact.SHA256
		results = append(results, artifact)
	}
	return results, nil
}

func (b *Backend) copyAndPublishOne(
	ctx context.Context,
	jobID string,
	item discoveredMedia,
	dstDir, targetPath string,
	claimedNames map[string]string,
	st *store.Store,
) (backend.ArtifactWire, error) {
	src, err := os.Open(item.realPath)
	if err != nil {
		return backend.ArtifactWire{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "打开 Drive 成品文件失败。").WithCause(err).WithJobID(jobID)
	}
	defer src.Close()

	tmp, err := os.CreateTemp(dstDir, ".starcomfyctl-fetch-*.tmp")
	if err != nil {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "创建本地临时文件失败。").WithCause(err).WithJobID(jobID)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	hasher := sha256.New()
	var headBuf [32]byte
	headN := 0
	buf := make([]byte, 64*1024)
	var copiedBytes int64
	for {
		n, rErr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if headN < len(headBuf) {
				c := copy(headBuf[headN:], chunk)
				headN += c
			}
			_, _ = hasher.Write(chunk)
			if _, wErr := tmp.Write(chunk); wErr != nil {
				_ = tmp.Close()
				return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "写入本地临时成品失败。").WithCause(wErr).WithJobID(jobID)
			}
			copiedBytes += int64(n)
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			_ = tmp.Close()
			return backend.ArtifactWire{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "读取 Drive 成品流失败。").WithCause(rErr).WithJobID(jobID)
		}
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "刷新本地临时成品失败。").WithCause(err).WithJobID(jobID)
	}
	if err := tmp.Close(); err != nil {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "关闭本地临时成品失败。").WithCause(err).WithJobID(jobID)
	}

	// Confirm source size remained equal during streaming copy and media header is valid.
	postStat, statErr := os.Stat(item.realPath)
	if statErr != nil || postStat.Size() != copiedBytes {
		return backend.ArtifactWire{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "Drive 文件仍在同步变化，请稍后重试取回。").WithJobID(jobID)
	}
	if copiedBytes <= 0 || !media.IsValidMediaHeader(headBuf[:headN], item.safeName) {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeIntegrityError, "Drive 输出文件校验未通过。").WithJobID(jobID)
	}

	sumHex := hex.EncodeToString(hasher.Sum(nil))
	if prevSum, dup := claimedNames[item.safeName]; dup && prevSum != sumHex {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeOutputConflict, fmt.Sprintf("Drive 输出目录包含同名异内容文件: %s", item.safeName)).WithJobID(jobID)
	}

	// Check existing targetPath on disk.
	reused := false
	if linfo, lErr := os.Lstat(targetPath); lErr == nil {
		if !linfo.Mode().IsRegular() {
			return backend.ArtifactWire{}, apperr.New(apperr.CodeOutputConflict, "本地输出路径已存在且非普通文件。").WithJobID(jobID)
		}
		existSum, hErr := hashLocalFile(targetPath)
		if hErr != nil {
			return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "校验既有本地输出文件失败。").WithCause(hErr).WithJobID(jobID)
		}
		if existSum != sumHex {
			return backend.ArtifactWire{}, apperr.New(apperr.CodeOutputConflict, "本地输出文件已存在且内容不同，拒绝覆盖。").WithJobID(jobID)
		}
		reused = true
	} else if !os.IsNotExist(lErr) {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "检查本地输出路径失败。").WithCause(lErr).WithJobID(jobID)
	} else {
		if err := os.Rename(tmpName, targetPath); err != nil {
			return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "原子发布本地输出文件失败。").WithCause(err).WithJobID(jobID)
		}
		cleanup = false
	}

	if err := st.SaveArtifact(ctx, store.ArtifactRecord{
		JobID:         jobID,
		RemoteLocator: item.relLocator,
		Bytes:         copiedBytes,
		SHA256:        sumHex,
		LocalPath:     targetPath,
	}); err != nil {
		return backend.ArtifactWire{}, apperr.As(err).WithJobID(jobID)
	}

	return backend.ArtifactWire{
		Path:   targetPath,
		Bytes:  copiedBytes,
		SHA256: sumHex,
		Reused: reused,
	}, nil
}

func hashLocalFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
