package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/backend"
	"starcomfyctl/internal/comfyapi"
	"starcomfyctl/internal/media"
	"starcomfyctl/internal/store"
	"starcomfyctl/internal/workflow"
)

// Backend implements backend.Backend over ComfyUI native HTTP endpoints.
type Backend struct {
	client comfyapi.ComfyClient
}

// New creates an HTTP backend wrapping ComfyClient.
func New(client comfyapi.ComfyClient) *Backend {
	return &Backend{client: client}
}

// Submit uploads any reference images with unique filenames, injects the API graph, and invokes POST /prompt once.
func (b *Backend) Submit(ctx context.Context, req backend.SubmitRequest) (backend.SubmitReceipt, error) {
	imageRefs := make([]string, 0, len(req.Images))
	for idx, img := range req.Images {
		ext := "." + img.Format
		if img.Format == "jpeg" {
			ext = ".jpg"
		}
		uniqueName := fmt.Sprintf("%s_%d%s", req.JobID, idx+1, ext)
		uploaded, err := b.client.UploadImage(ctx, uniqueName, img.Raw)
		if err != nil {
			return backend.SubmitReceipt{}, err
		}
		imageRefs = append(imageRefs, uploaded.WorkflowValue())
	}

	graph, err := req.Workflow.InstantiateGraph(workflow.InjectParams{
		Prompt:      req.Prompt,
		HasNegative: req.HasNegative,
		Negative:    req.Negative,
		Seed:        req.Seed,
		ImageRefs:   imageRefs,
	})
	if err != nil {
		return backend.SubmitReceipt{}, err
	}

	ack, err := b.client.SubmitPrompt(ctx, req.ClientID, graph)
	if err != nil {
		return backend.SubmitReceipt{}, err
	}
	pid := ack.PromptID
	return backend.SubmitReceipt{
		Status:   store.StatusAccepted,
		RemoteID: &pid,
	}, nil
}

// Observe queries /history/{prompt_id} first, then /queue, and re-checks /history once after a brief pause
// to avoid missing jobs that finished between the two HTTP calls.
func (b *Backend) Observe(ctx context.Context, job *store.JobRecord) (backend.Observation, error) {
	if job.RemoteID == nil || *job.RemoteID == "" {
		// Verify backend connectivity/auth even when job lacks a prompt_id (e.g. crashed during SUBMITTING).
		if _, err := b.client.Queue(ctx); err != nil {
			return backend.Observation{}, err
		}
		return backend.Observation{
			Status: store.StatusUnknown,
			Reason: "missing_remote_prompt_id",
		}, nil
	}

	promptID := *job.RemoteID
	entry, found, err := b.client.History(ctx, promptID)
	if err != nil {
		return backend.Observation{}, err
	}
	if found {
		return observationFromHistory(entry), nil
	}

	// Terminal HTTP states must never regress if server restarted and cleared /history.
	if job.Status == store.StatusCompleted || job.Status == store.StatusFailed {
		return backend.Observation{
			Status:        job.Status,
			MediaCount:    job.MediaCount,
			FailureCode:   job.FailureCode,
			RemoteOutputs: job.RemoteOutputs,
			Reason:        "terminal_preserved",
		}, nil
	}

	q, err := b.client.Queue(ctx)
	if err != nil {
		return backend.Observation{}, err
	}
	if q.Running[promptID] {
		return backend.Observation{
			Status: store.StatusRunning,
			Reason: "in_queue_running",
		}, nil
	}
	if q.Pending[promptID] {
		return backend.Observation{
			Status: store.StatusPending,
			Reason: "in_queue_pending",
		}, nil
	}

	// Brief backoff and second history check to handle history/queue transition race.
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return backend.Observation{}, apperr.New(apperr.CodeInterrupted, "查询已中断。")
		}
		return backend.Observation{}, apperr.NewRetryableRead(apperr.CodeReadFailed, "查询历史超时。")
	case <-time.After(120 * time.Millisecond):
	}

	entry2, found2, err2 := b.client.History(ctx, promptID)
	if err2 != nil {
		return backend.Observation{}, err2
	}
	if found2 {
		return observationFromHistory(entry2), nil
	}

	return backend.Observation{
		Status: store.StatusUnknown,
		Reason: "not_found_in_history_or_queue",
	}, nil
}

func observationFromHistory(entry comfyapi.HistoryEntry) backend.Observation {
	if entry.Failed {
		code := apperr.CodeExecutionFailed
		return backend.Observation{
			Status:      store.StatusFailed,
			FailureCode: &code,
			Reason:      "remote_execution_failed",
		}
	}
	count := len(entry.Outputs)
	return backend.Observation{
		Status:        store.StatusCompleted,
		MediaCount:    count,
		RemoteOutputs: entry.Outputs,
		Reason:        "remote_completed",
	}
}

// Fetch downloads all formal output artifacts for a COMPLETED HTTP job into dstDir using atomic temp files.
func (b *Backend) Fetch(ctx context.Context, job *store.JobRecord, dstDir string, st *store.Store) ([]backend.ArtifactWire, error) {
	outputs := job.RemoteOutputs
	if len(outputs) == 0 && job.RemoteID != nil && *job.RemoteID != "" {
		entry, found, err := b.client.History(ctx, *job.RemoteID)
		if err != nil {
			return nil, err
		}
		if found {
			outputs = entry.Outputs
		}
	}
	if len(outputs) == 0 {
		return nil, apperr.New(apperr.CodeNoOutput, "任务已完成，但没有任何正式媒体成品可供取回。").WithJobID(job.JobID)
	}

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "无法创建输出目录。").WithCause(err).WithJobID(job.JobID)
	}

	results := make([]backend.ArtifactWire, 0, len(outputs))
	claimedNames := make(map[string]string, len(outputs)) // safeName -> sha256 within current fetch

	for _, ref := range outputs {
		safeName, err := media.ValidateSafeFilename(ref.Filename)
		if err != nil {
			return nil, apperr.As(err).WithJobID(job.JobID)
		}
		targetPath := filepath.Join(dstDir, safeName)

		// Fast reuse check if artifact was previously fetched and local file still matches recorded SHA-256.
		prevRec, err := st.GetArtifact(ctx, job.JobID, ref.Locator())
		if err != nil {
			return nil, apperr.As(err).WithJobID(job.JobID)
		}
		if prevRec != nil {
			if ok, size, sum, conflictErr := verifyExistingTarget(targetPath, prevRec.SHA256, job.JobID); conflictErr != nil {
				return nil, conflictErr
			} else if ok {
				claimedNames[safeName] = sum
				results = append(results, backend.ArtifactWire{
					Path:   targetPath,
					Bytes:  size,
					SHA256: sum,
					Reused: true,
				})
				continue
			}
		}

		// Stream download into a same-directory temporary file.
		artifact, err := b.downloadAndPublishOne(ctx, job.JobID, ref, dstDir, safeName, targetPath, claimedNames, st)
		if err != nil {
			return nil, err
		}
		claimedNames[safeName] = artifact.SHA256
		results = append(results, artifact)
	}
	return results, nil
}

func (b *Backend) downloadAndPublishOne(
	ctx context.Context,
	jobID string,
	ref store.RemoteOutputRef,
	dstDir, safeName, targetPath string,
	claimedNames map[string]string,
	st *store.Store,
) (backend.ArtifactWire, error) {
	tmp, err := os.CreateTemp(dstDir, ".starcomfyctl-fetch-*.tmp")
	if err != nil {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "无法创建下载临时文件。").WithCause(err).WithJobID(jobID)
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
	var totalBytes int64

	writer := writerFunc(func(p []byte) (int, error) {
		if headN < len(headBuf) {
			copied := copy(headBuf[headN:], p)
			headN += copied
		}
		totalBytes += int64(len(p))
		_, _ = hasher.Write(p)
		return tmp.Write(p)
	})

	if dlErr := b.client.Download(ctx, ref, writer); dlErr != nil {
		_ = tmp.Close()
		return backend.ArtifactWire{}, apperr.As(dlErr).WithJobID(jobID)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "刷新临时成品文件失败。").WithCause(err).WithJobID(jobID)
	}
	if err := tmp.Close(); err != nil {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeStoreError, "关闭临时成品文件失败。").WithCause(err).WithJobID(jobID)
	}

	if totalBytes <= 0 || !media.IsValidMediaHeader(headBuf[:headN], safeName) {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeIntegrityError, "下载的远端文件内容为空或非有效媒体格式。").WithJobID(jobID)
	}
	sumHex := hex.EncodeToString(hasher.Sum(nil))

	if prevSum, collision := claimedNames[safeName]; collision && prevSum != sumHex {
		return backend.ArtifactWire{}, apperr.New(apperr.CodeOutputConflict, fmt.Sprintf("同一任务包含同名异内容的输出文件: %s", safeName)).WithJobID(jobID)
	}

	// Check if targetPath already exists on disk.
	reused, err := publishOrReuseTemp(tmpName, targetPath, sumHex, jobID)
	if err != nil {
		return backend.ArtifactWire{}, err
	}
	if !reused {
		cleanup = false // tmpName was renamed to targetPath
	}

	if err := st.SaveArtifact(ctx, store.ArtifactRecord{
		JobID:         jobID,
		RemoteLocator: ref.Locator(),
		Bytes:         totalBytes,
		SHA256:        sumHex,
		LocalPath:     targetPath,
	}); err != nil {
		return backend.ArtifactWire{}, apperr.As(err).WithJobID(jobID)
	}

	return backend.ArtifactWire{
		Path:   targetPath,
		Bytes:  totalBytes,
		SHA256: sumHex,
		Reused: reused,
	}, nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func verifyExistingTarget(targetPath, expectedSHA256, jobID string) (matched bool, size int64, sum string, err error) {
	linfo, statErr := os.Lstat(targetPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return false, 0, "", nil
		}
		return false, 0, "", apperr.New(apperr.CodeStoreError, "无法检查既有输出文件。").WithCause(statErr).WithJobID(jobID)
	}
	if !linfo.Mode().IsRegular() {
		return false, 0, "", apperr.New(apperr.CodeOutputConflict, "目标输出路径已存在且不是普通文件。").WithJobID(jobID)
	}
	existingSize, existingSum, hErr := hashFile(targetPath)
	if hErr != nil {
		return false, 0, "", apperr.New(apperr.CodeStoreError, "校验既有输出文件失败。").WithCause(hErr).WithJobID(jobID)
	}
	if existingSum != expectedSHA256 {
		return false, 0, "", apperr.New(apperr.CodeOutputConflict, "目标输出路径已存在不同内容的文件，拒绝覆盖。").WithJobID(jobID)
	}
	return true, existingSize, existingSum, nil
}

func publishOrReuseTemp(tmpName, targetPath, expectedSHA256, jobID string) (reused bool, err error) {
	matched, _, _, conflictErr := verifyExistingTarget(targetPath, expectedSHA256, jobID)
	if conflictErr != nil {
		return false, conflictErr
	}
	if matched {
		return true, nil
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return false, apperr.New(apperr.CodeStoreError, "原子发布成品文件失败。").WithCause(err).WithJobID(jobID)
	}
	return false, nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
