package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/backend"
	"starcomfyctl/internal/backend/drive"
	"starcomfyctl/internal/backend/httpapi"
	"starcomfyctl/internal/catalog"
	"starcomfyctl/internal/comfyapi"
	"starcomfyctl/internal/config"
	"starcomfyctl/internal/media"
	"starcomfyctl/internal/store"
	"starcomfyctl/internal/workflow"
)

// Result wraps a successful command payload and non-nil warnings slice.
type Result struct {
	Data     any
	Warnings []string
}

func okResult(data any, warnings ...string) *Result {
	w := make([]string, 0, len(warnings))
	w = append(w, warnings...)
	return &Result{
		Data:     data,
		Warnings: w,
	}
}

// App coordinates Contract 1.0 use cases across config, catalog, SQLite store, and backends.
type App struct {
	cat *catalog.Catalog
}

// New initializes the application with all 12 embedded workflows validated.
func New() (*App, error) {
	cat, err := catalog.LoadBuiltins()
	if err != nil {
		return nil, err
	}
	return &App{cat: cat}, nil
}

// VersionWire matches Contract 1.0 section 5 `Version`.
type VersionWire struct {
	Name            string `json:"name"`
	Version         string `json:"version"`
	ContractVersion string `json:"contract_version"`
}

// Version executes `starcomfyctl version` without reading files or network.
func (a *App) Version() (*Result, error) {
	return okResult(VersionWire{
		Name:            apperr.AppName,
		Version:         apperr.AppVersion,
		ContractVersion: apperr.ContractVersion,
	}), nil
}

// Init executes `starcomfyctl init`.
func (a *App) Init(configOverride string) (*Result, error) {
	loc, err := config.ResolveLocations(configOverride)
	if err != nil {
		return nil, err
	}
	created, err := config.Init(loc)
	if err != nil {
		return nil, err
	}
	return okResult(map[string]any{
		"config_path": loc.ConfigPath,
		"created":     created,
	}), nil
}

// ProfileWire matches Contract 1.0 section 5 `Profile`.
type ProfileWire struct {
	Name    string `json:"name"`
	Backend string `json:"backend"`
	GPU     string `json:"gpu"`
}

func toProfileWire(p config.ProfileConfig) ProfileWire {
	return ProfileWire{
		Name:    p.Name,
		Backend: p.Backend,
		GPU:     p.GPU,
	}
}

// ProfileList executes `starcomfyctl profile list`.
func (a *App) ProfileList(configOverride string) (*Result, error) {
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	current, err := cfg.EffectiveDefaultProfile()
	if err != nil {
		return nil, err
	}
	sorted := cfg.SortedProfiles()
	items := make([]ProfileWire, 0, len(sorted))
	for _, p := range sorted {
		items = append(items, toProfileWire(p))
	}
	return okResult(map[string]any{
		"current": current,
		"items":   items,
	}), nil
}

// ProfileShow executes `starcomfyctl profile show [--profile NAME]`.
func (a *App) ProfileShow(configOverride, cliProfile string) (*Result, error) {
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	p, err := cfg.ResolveProfile(cliProfile)
	if err != nil {
		return nil, err
	}
	return okResult(toProfileWire(p)), nil
}

// ProfileUse executes `starcomfyctl profile use NAME`.
func (a *App) ProfileUse(configOverride, target string) (*Result, error) {
	loc, err := config.ResolveLocations(configOverride)
	if err != nil {
		return nil, err
	}
	prev, curr, err := config.UseProfile(loc, target)
	if err != nil {
		return nil, err
	}
	return okResult(map[string]any{
		"previous": prev,
		"current":  curr,
	}), nil
}

// CheckWire matches Contract 1.0 section 5 `Check`.
type CheckWire struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Code string `json:"code"`
}

// Doctor executes `starcomfyctl doctor [--profile NAME]` strictly read-only.
func (a *App) Doctor(ctx context.Context, configOverride, cliProfile string) (*Result, error) {
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	p, err := cfg.ResolveProfile(cliProfile)
	if err != nil {
		return nil, err
	}

	var checks []CheckWire
	var firstFailure *apperr.Error
	recordFail := func(name string, err error) {
		ae := apperr.As(err)
		checks = append(checks, CheckWire{Name: name, OK: false, Code: ae.Code})
		if firstFailure == nil {
			firstFailure = ae
		}
	}

	// 1. Workspace & paths check (read-only)
	if wsInfo, wsErr := os.Stat(cfg.Paths.Workspace); wsErr != nil || !wsInfo.IsDir() {
		recordFail("workspace", apperr.New(apperr.CodeConfigInvalid, "paths.workspace 目录不存在或不可访问。"))
	} else {
		inputsOK := true
		for _, inDir := range cfg.Paths.Inputs {
			if info, inErr := os.Stat(inDir); inErr != nil || !info.IsDir() {
				inputsOK = false
				break
			}
		}
		if !inputsOK {
			recordFail("workspace", apperr.New(apperr.CodeConfigInvalid, "paths.inputs 目录不存在或不可访问。"))
		} else {
			checks = append(checks, CheckWire{Name: "workspace", OK: true, Code: "OK"})
		}
	}

	// 2. Local SQLite store location check (read-only if DB doesn't exist yet)
	if dbErr := checkStoreReadOnly(cfg.DBPath); dbErr != nil {
		recordFail("store", dbErr)
	} else {
		checks = append(checks, CheckWire{Name: "store", OK: true, Code: "OK"})
	}

	// 3. Backend checks
	switch p.Backend {
	case "drive":
		drv := drive.New(p.Hub)
		if hErr := drv.CheckHubReady(); hErr != nil {
			recordFail("hub", hErr)
		} else {
			checks = append(checks, CheckWire{Name: "hub", OK: true, Code: "OK"})
		}

	case "http":
		client := comfyapi.NewClient(p, cfg.Limits.HTTPTimeout)
		if _, _, aErr := client.CheckAuthReady(); aErr != nil {
			recordFail("auth", aErr)
		} else {
			checks = append(checks, CheckWire{Name: "auth", OK: true, Code: "OK"})
			stats, sErr := client.SystemStats(ctx)
			if sErr != nil {
				recordFail("system_stats", sErr)
			} else if p.GPU == "auto" {
				if _, gErr := comfyapi.ResolveAutoGPU(stats); gErr != nil {
					recordFail("system_stats", gErr)
				} else {
					checks = append(checks, CheckWire{Name: "system_stats", OK: true, Code: "OK"})
				}
			} else {
				checks = append(checks, CheckWire{Name: "system_stats", OK: true, Code: "OK"})
			}

			if _, oErr := client.ObjectInfo(ctx); oErr != nil {
				recordFail("object_info", oErr)
			} else {
				checks = append(checks, CheckWire{Name: "object_info", OK: true, Code: "OK"})
			}
		}
	}

	if firstFailure != nil {
		return nil, firstFailure.WithDetails(map[string]any{
			"profile": p.Name,
			"backend": p.Backend,
			"checks":  checks,
		})
	}

	return okResult(map[string]any{
		"profile": p.Name,
		"backend": p.Backend,
		"checks":  checks,
	}), nil
}

func checkStoreReadOnly(dbPath string) error {
	if info, err := os.Stat(dbPath); err == nil {
		if !info.Mode().IsRegular() {
			return apperr.New(apperr.CodeStoreError, "本地数据库路径不是普通文件。")
		}
		f, oErr := os.Open(dbPath)
		if oErr != nil {
			return apperr.New(apperr.CodeStoreError, "无法读取本地数据库文件。").WithCause(oErr)
		}
		_ = f.Close()
		return nil
	} else if !os.IsNotExist(err) {
		return apperr.New(apperr.CodeStoreError, "无法访问本地数据库路径。").WithCause(err)
	}
	// Check deepest existing parent directory of dbPath is accessible.
	cur := filepath.Dir(dbPath)
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return apperr.New(apperr.CodeStoreError, "本地数据库父路径不是目录。")
			}
			return nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return apperr.New(apperr.CodeStoreError, "本地数据库父目录不可用。")
		}
		cur = parent
	}
}

// WorkflowList executes `starcomfyctl workflow list [--profile NAME]`.
func (a *App) WorkflowList(configOverride, cliProfile string) (*Result, error) {
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	if _, err := cfg.ResolveProfile(cliProfile); err != nil {
		return nil, err
	}
	specs, err := a.cat.LoadAll(cfg.Paths.Workflows)
	if err != nil {
		return nil, err
	}
	items := make([]workflow.Summary, 0, len(specs))
	for _, s := range specs {
		items = append(items, s.ToSummary())
	}
	return okResult(map[string]any{
		"items": items,
	}), nil
}

// WorkflowInspect executes `starcomfyctl workflow inspect NAME [--profile NAME]`.
func (a *App) WorkflowInspect(configOverride, cliProfile, name string) (*Result, error) {
	if !workflow.ValidateName(name) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "工作流名称格式非法。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	if _, err := cfg.ResolveProfile(cliProfile); err != nil {
		return nil, err
	}
	spec, err := a.cat.Lookup(cfg.Paths.Workflows, name)
	if err != nil {
		return nil, err
	}
	return okResult(spec.ToInspectSummary()), nil
}

// WorkflowValidate executes `starcomfyctl workflow validate [NAME] [--profile NAME]`.
func (a *App) WorkflowValidate(ctx context.Context, configOverride, cliProfile, name string) (*Result, error) {
	if name != "" && !workflow.ValidateName(name) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "工作流名称格式非法。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	p, err := cfg.ResolveProfile(cliProfile)
	if err != nil {
		return nil, err
	}

	if name == "" {
		specs, err := a.cat.LoadAll(cfg.Paths.Workflows)
		if err != nil {
			return nil, err
		}
		return okResult(map[string]any{
			"checked": len(specs),
			"scope":   "local",
		}), nil
	}

	spec, err := a.cat.Lookup(cfg.Paths.Workflows, name)
	if err != nil {
		return nil, err
	}
	if p.Backend == "drive" {
		if !spec.BuiltIn {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, "Drive 环境不支持自定义工作流。")
		}
		return okResult(map[string]any{
			"checked": 1,
			"scope":   "local",
		}), nil
	}

	client := comfyapi.NewClient(p, cfg.Limits.HTTPTimeout)
	objInfo, err := client.ObjectInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := spec.ValidateAgainstObjectInfo(objInfo); err != nil {
		return nil, err
	}
	return okResult(map[string]any{
		"checked": 1,
		"scope":   "remote",
	}), nil
}

// SubmitCommandOptions holds parsed parameters for generate, edit, video, and submit.
type SubmitCommandOptions struct {
	ConfigOverride string
	CLIProfile     string
	Action         string // "generate" | "edit" | "video" | "submit"
	HasModel       bool
	Model          string
	HasWorkflow    bool
	Workflow       string
	HasPrompt      bool
	Prompt         string
	HasPromptFile  bool
	PromptFile     string
	Images         []string
	HasNegative    bool
	Negative       string
	HasSeed        bool
	Seed           int64
	RequestID      string
	DryRun         bool
}

// PlanWire matches Contract 1.0 section 5 `Plan` (no job_id or remote_id).
type PlanWire struct {
	DryRun     bool   `json:"dry_run"`
	Profile    string `json:"profile"`
	Backend    string `json:"backend"`
	Workflow   string `json:"workflow"`
	ImageCount int    `json:"image_count"`
	Seed       *int64 `json:"seed"`
	Width      *int   `json:"width"`
	Height     *int   `json:"height"`
	Frames     *int   `json:"frames"`
	FPS        *int   `json:"fps"`
}

// ValidateSubmitSyntax performs pure syntax and mutual-exclusion checks BEFORE reading config or files.
func ValidateSubmitSyntax(opts SubmitCommandOptions) (*int64, error) {
	if opts.CLIProfile != "" && !config.ValidateProfileName(opts.CLIProfile) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称格式非法。")
	}
	if opts.HasPrompt == opts.HasPromptFile {
		return nil, apperr.New(apperr.CodeInvalidArgument, "必须且只能指定 --prompt 或 --prompt-file 之一。")
	}
	if opts.HasPrompt {
		if err := validatePromptText(opts.Prompt); err != nil {
			return nil, err
		}
	}
	if opts.HasPromptFile {
		if err := media.RejectRemoteOrURL(opts.PromptFile); err != nil {
			return nil, err
		}
	}
	for _, img := range opts.Images {
		if err := media.RejectRemoteOrURL(img); err != nil {
			return nil, err
		}
	}
	if opts.HasNegative {
		if err := validateNegativeText(opts.Negative); err != nil {
			return nil, err
		}
	}

	var explicitSeed *int64
	if opts.HasSeed {
		if opts.Seed < -1 || opts.Seed > workflow.MaxSeed {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--seed 超出允许范围 (-1 或 0..9007199254740991)。")
		}
		if opts.Seed >= 0 {
			v := opts.Seed
			explicitSeed = &v
		}
	}

	if opts.RequestID != "" && !store.ValidateRequestID(opts.RequestID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--request-id 格式非法。")
	}

	if opts.Action == "submit" {
		if !opts.HasWorkflow || !workflow.ValidateName(opts.Workflow) {
			return nil, apperr.New(apperr.CodeInvalidArgument, "submit 必须通过 --workflow 指定有效的工作流名（不含路径或 .json）。")
		}
		if opts.HasModel {
			return nil, apperr.New(apperr.CodeInvalidArgument, "submit --workflow 不能与 --model 同时使用。")
		}
	} else {
		if opts.HasWorkflow {
			return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("%s 命令不接受 --workflow，请使用 submit 命令。", opts.Action))
		}
		if opts.HasModel {
			if _, err := catalog.ValidateActionModelAndImages(opts.Action, opts.Model, len(opts.Images)); err != nil {
				return nil, err
			}
		}
	}
	return explicitSeed, nil
}

// ExecuteSubmit runs the unified planning, validation, deduplication, and submission pipeline
// for `generate`, `edit`, `video`, and `submit`.
func (a *App) ExecuteSubmit(ctx context.Context, opts SubmitCommandOptions) (*Result, error) {
	explicitSeed, err := ValidateSubmitSyntax(opts)
	if err != nil {
		return nil, err
	}

	cfg, err := loadConfig(opts.ConfigOverride)
	if err != nil {
		return nil, err
	}
	profile, err := cfg.ResolveProfile(opts.CLIProfile)
	if err != nil {
		return nil, err
	}

	// Resolve effective model & check static action/model/image-count compatibility.
	resolvedModel := opts.Model
	if opts.Action != "submit" {
		if !opts.HasModel {
			switch opts.Action {
			case "generate":
				resolvedModel = cfg.Defaults.Generate
			case "edit":
				resolvedModel = cfg.Defaults.Edit
			case "video":
				resolvedModel = cfg.Defaults.Video
			}
		}
		if _, err := catalog.ValidateActionModelAndImages(opts.Action, resolvedModel, len(opts.Images)); err != nil {
			return nil, err
		}
	}

	// Read and validate prompt text.
	promptText := opts.Prompt
	if opts.HasPromptFile {
		promptText, err = readValidatedPromptFile(cfg.Paths.Workspace, cfg.Paths.Inputs, opts.PromptFile)
		if err != nil {
			return nil, err
		}
	}

	// Validate all input reference images (path boundary, magic bytes, dimensions, decode, SHA-256).
	validatedImages := make([]*media.ValidatedImage, 0, len(opts.Images))
	imageHashes := make([]string, 0, len(opts.Images))
	for _, rawImgPath := range opts.Images {
		vi, imgErr := media.LoadAndValidateImage(
			cfg.Paths.Workspace,
			cfg.Paths.Inputs,
			rawImgPath,
			cfg.Limits.MaxImageBytes,
			cfg.Limits.MaxImagePixels,
		)
		if imgErr != nil {
			return nil, imgErr
		}
		validatedImages = append(validatedImages, vi)
		imageHashes = append(imageHashes, vi.SHA256)
	}

	// Pre-lookup explicit workflow for `submit` before remote probing.
	var explicitSpec *workflow.Spec
	customDigest := ""
	if opts.Action == "submit" {
		explicitSpec, err = a.cat.Lookup(cfg.Paths.Workflows, opts.Workflow)
		if err != nil {
			return nil, err
		}
		if len(validatedImages) < explicitSpec.MinImages || len(validatedImages) > explicitSpec.MaxImages {
			return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("工作流 %s 要求 %d..%d 张输入图，实际提供 %d 张。", explicitSpec.Name, explicitSpec.MinImages, explicitSpec.MaxImages, len(validatedImages)))
		}
		if profile.Backend == "drive" && !explicitSpec.BuiltIn {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, "Drive 环境仅允许提交内置预设工作流。")
		}
		if profile.Backend == "drive" && explicitSpec.GPU != profile.GPU {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("内置工作流 %s 与当前 Drive Profile 档位 (%s) 不一致。", explicitSpec.Name, profile.GPU))
		}
		if opts.HasNegative && !explicitSpec.SupportsNegative {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 不支持 --negative 参数。", explicitSpec.Name))
		}
		if explicitSeed != nil && !explicitSpec.SupportsSeed {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 无种子节点，不接受显式 --seed。", explicitSpec.Name))
		}
		if !explicitSpec.BuiltIn {
			customDigest = explicitSpec.Digest
		}
	} else if resolvedModel == "krea2" && opts.HasNegative {
		// Krea 2 presets never support negative prompt on any GPU tier.
		return nil, apperr.New(apperr.CodeUnsupportedCapability, "Krea 2 预设不支持 --negative 参数。")
	}

	// Build canonical intent hash BEFORE any remote probing so existing request_ids deduplicate offline!
	seedSpec := "AUTO"
	if explicitSeed != nil {
		seedSpec = fmt.Sprintf("%d", *explicitSeed)
	}
	intent := store.IntentCanonical{
		ProfileTarget:  profile.TargetIdentity(),
		ProfileBackend: profile.Backend,
		ProfileGPU:     profile.GPU,
		Prompt:         promptText,
		ImageHashes:    imageHashes,
		HasNegative:    opts.HasNegative,
		Negative:       opts.Negative,
		SeedSpec:       seedSpec,
	}
	if opts.Action == "submit" {
		intent.Mode = "submit"
		intent.Workflow = explicitSpec.Name
		intent.CustomDigest = customDigest
	} else {
		intent.Mode = "route"
		intent.Action = opts.Action
		intent.Model = resolvedModel
	}
	intentHash, err := store.HashIntent(intent)
	if err != nil {
		return nil, err
	}

	// Contract 6.1: For real submissions with an existing request_id, compare intent BEFORE any remote probing!
	var st *store.Store
	if !opts.DryRun {
		st, err = store.Open(ctx, cfg.DBPath)
		if err != nil {
			return nil, err
		}
		defer st.Close()

		if opts.RequestID != "" {
			existing, fErr := st.FindByRequestID(ctx, opts.RequestID)
			if fErr != nil {
				return nil, fErr
			}
			if existing != nil {
				if existing.IntentHash != intentHash {
					return nil, apperr.New(apperr.CodeRequestConflict, "request_id 已存在但参数或目标环境与原请求不一致。").WithJobID(existing.JobID)
				}
				wire, warns := existing.ToWire(true)
				return okResult(wire, warns...), nil
			}
		}
	}

	// Resolve GPU tier and perform remote /object_info check on HTTP profiles.
	var httpClient *comfyapi.Client
	gpuTier := profile.GPU
	if profile.Backend == "http" {
		httpClient = comfyapi.NewClient(profile, cfg.Limits.HTTPTimeout)
		if _, _, aErr := httpClient.CheckAuthReady(); aErr != nil {
			return nil, aErr
		}
		if gpuTier == "auto" {
			stats, sErr := httpClient.SystemStats(ctx)
			if sErr != nil {
				return nil, sErr
			}
			gpuTier, err = comfyapi.ResolveAutoGPU(stats)
			if err != nil {
				return nil, err
			}
		}
	}

	var spec *workflow.Spec
	if opts.Action == "submit" {
		spec = explicitSpec
		if spec.BuiltIn && spec.GPU != gpuTier {
			return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("内置工作流 %s 要求 %s 档位，与选定环境的 %s 档位不一致。", spec.Name, spec.GPU, gpuTier))
		}
	} else {
		spec, err = a.cat.Route(opts.Action, resolvedModel, len(validatedImages), gpuTier)
		if err != nil {
			return nil, err
		}
	}

	if opts.HasNegative && !spec.SupportsNegative {
		return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 不支持 --negative 参数。", spec.Name))
	}
	if explicitSeed != nil && !spec.SupportsSeed {
		return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 不包含种子节点，不接受显式 --seed。", spec.Name))
	}

	if profile.Backend == "http" {
		objInfo, oErr := httpClient.ObjectInfo(ctx)
		if oErr != nil {
			return nil, oErr
		}
		if vErr := spec.ValidateAgainstObjectInfo(objInfo); vErr != nil {
			return nil, vErr
		}
	}

	// Dry-run returns Plan without creating tasks, drawing seeds, or writing files.
	if opts.DryRun {
		return okResult(PlanWire{
			DryRun:     true,
			Profile:    profile.Name,
			Backend:    profile.Backend,
			Workflow:   spec.Name,
			ImageCount: len(validatedImages),
			Seed:       explicitSeed, // nil when AUTO
			Width:      spec.Width,
			Height:     spec.Height,
			Frames:     spec.Frames,
			FPS:        spec.FPS,
		}), nil
	}

	// Real submission: acquire one-time submission right in SQLite BEFORE network/Drive writes.
	reqID := opts.RequestID
	if reqID == "" {
		reqID, err = store.GenerateRequestID()
		if err != nil {
			return nil, err
		}
	}

	rec, claimed, err := st.ClaimOrReuseSubmission(ctx, store.ClaimSubmissionInput{
		RequestID:  reqID,
		IntentHash: intentHash,
		ProfileSnapshot: store.ProfileSnapshot{
			Name:    profile.Name,
			Backend: profile.Backend,
			GPU:     gpuTier,
			Target:  profile.TargetIdentity(),
		},
		WorkflowName:   spec.Name,
		WorkflowDigest: spec.Digest,
		SupportsSeed:   spec.SupportsSeed,
		ExplicitSeed:   explicitSeed,
	})
	if err != nil {
		return nil, err
	}
	if !claimed {
		wire, warns := rec.ToWire(true)
		return okResult(wire, warns...), nil
	}

	// Execute one-time backend submission outside the SQLite transaction.
	var be backend.Backend
	if profile.Backend == "drive" {
		be = drive.New(profile.Hub)
	} else {
		be = httpapi.New(httpClient)
	}

	clientID := ""
	if rec.ClientID != nil {
		clientID = *rec.ClientID
	}
	receipt, subErr := be.Submit(ctx, backend.SubmitRequest{
		JobID:       rec.JobID,
		ClientID:    clientID,
		Workflow:    spec,
		Prompt:      promptText,
		HasNegative: opts.HasNegative,
		Negative:    opts.Negative,
		Seed:        rec.Seed,
		Images:      validatedImages,
	})
	if subErr != nil {
		ae := apperr.As(subErr)
		if ae.Code == apperr.CodeSubmissionUnknown {
			_, _ = st.UpdateJobState(context.Background(), rec.JobID, store.StateUpdate{
				NewStatus: store.StatusUnknown,
				Reason:    "submission_unknown",
			})
			return nil, ae.WithJobID(rec.JobID)
		}
		failCode := ae.Code
		_, _ = st.UpdateJobState(context.Background(), rec.JobID, store.StateUpdate{
			NewStatus:   store.StatusFailed,
			FailureCode: &failCode,
			Reason:      "submission_failed_" + strings.ToLower(ae.Code),
		})
		// Submission failures are NEVER retryable via automatic re-submission.
		ae.Retryable = false
		return nil, ae.WithJobID(rec.JobID)
	}

	updated, uErr := st.UpdateJobState(context.Background(), rec.JobID, store.StateUpdate{
		NewStatus: receipt.Status,
		RemoteID:  receipt.RemoteID,
		Reason:    "submitted",
	})
	if uErr != nil {
		return nil, apperr.As(uErr).WithJobID(rec.JobID)
	}
	wire, warns := updated.ToWire(false)
	return okResult(wire, warns...), nil
}

// JobsList executes `starcomfyctl jobs list [--request-id RID] [--limit N]`.
func (a *App) JobsList(ctx context.Context, configOverride, requestID string, limit int) (*Result, error) {
	if requestID != "" && !store.ValidateRequestID(requestID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--request-id 格式非法。")
	}
	if limit < 1 || limit > 100 {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--limit 必须在 1..100 范围内。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	if _, statErr := os.Stat(cfg.DBPath); os.IsNotExist(statErr) {
		return okResult(map[string]any{
			"items": []store.JobWire{},
		}), nil
	}
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	records, err := st.ListJobs(ctx, requestID, limit)
	if err != nil {
		return nil, err
	}
	items := make([]store.JobWire, 0, len(records))
	for _, r := range records {
		w, _ := r.ToWire(false)
		items = append(items, w)
	}
	return okResult(map[string]any{
		"items": items,
	}), nil
}

// JobsShow executes `starcomfyctl jobs show ID` locally without touching the network.
func (a *App) JobsShow(ctx context.Context, configOverride, jobID string) (*Result, error) {
	if !store.ValidateJobID(jobID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "job_id 格式非法，必须为 32 位小写十六进制。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	st, err := openExistingOrNewStore(ctx, cfg.DBPath, jobID)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	rec, err := st.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	wire, warns := rec.ToWire(false)
	return okResult(wire, warns...), nil
}

// Status executes `starcomfyctl status ID`, probing the original bound backend once.
// Successful reads of any job state (including FAILED or UNKNOWN) exit 0 per Contract 1.0 section 6.2.
func (a *App) Status(ctx context.Context, configOverride, jobID string) (*Result, error) {
	if !store.ValidateJobID(jobID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "job_id 格式非法，必须为 32 位小写十六进制。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	st, err := openExistingOrNewStore(ctx, cfg.DBPath, jobID)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	rec, err := st.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	be, err := resolveBoundBackend(cfg, rec)
	if err != nil {
		return nil, err
	}

	updated, err := observeAndPersist(ctx, st, be, rec)
	if err != nil {
		return nil, apperr.As(err).WithJobID(jobID)
	}
	wire, warns := updated.ToWire(false)
	return okResult(wire, warns...), nil
}

// Wait executes `starcomfyctl wait ID [--timeout D] [--wait-for-output]`.
func (a *App) Wait(ctx context.Context, configOverride, jobID string, timeout time.Duration, waitForOutput bool) (*Result, error) {
	if !store.ValidateJobID(jobID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "job_id 格式非法，必须为 32 位小写十六进制。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}
	st, err := openExistingOrNewStore(ctx, cfg.DBPath, jobID)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	rec, err := st.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if waitForOutput && rec.Backend != "drive" {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--wait-for-output 仅限 Drive 后端任务使用。")
	}

	be, err := resolveBoundBackend(cfg, rec)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	pollInterval := cfg.Limits.PollInterval
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	// On Drive --wait-for-output with short timeouts, poll more responsively (capped at 500ms..pollInterval).
	if rec.Backend == "drive" && waitForOutput && pollInterval > 500*time.Millisecond {
		pollInterval = 500 * time.Millisecond
	}

	for {
		if ctx.Err() != nil {
			return nil, apperr.New(apperr.CodeInterrupted, "等待已被用户中断，远端任务未受影响。").WithJobID(jobID)
		}

		reqTimeout := cfg.Limits.HTTPTimeout
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, apperr.NewRetryableRead(apperr.CodeWaitTimeout, "等待任务完成超时，任务可能仍在运行，请稍后使用 status 查询。").WithJobID(jobID)
		}
		if rem < reqTimeout {
			reqTimeout = rem
		}
		iterCtx, cancel := context.WithTimeout(ctx, reqTimeout)
		updated, obsErr := observeAndPersist(iterCtx, st, be, rec)
		cancel()

		if obsErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, apperr.New(apperr.CodeInterrupted, "等待已被用户中断，远端任务未受影响。").WithJobID(jobID)
			}
			ae := apperr.As(obsErr)
			if time.Now().After(deadline) && (ae.Code == apperr.CodeReadFailed || ae.Code == apperr.CodeBackendUnavailable) {
				return nil, apperr.NewRetryableRead(apperr.CodeWaitTimeout, "等待任务完成超时。").WithJobID(jobID)
			}
			return nil, ae.WithJobID(jobID)
		}
		rec = updated

		switch rec.Status {
		case store.StatusStaged:
			if !waitForOutput {
				wire, warns := rec.ToWire(false)
				return okResult(wire, warns...), nil
			}
		case store.StatusCompleted, store.StatusAvailable:
			wire, warns := rec.ToWire(false)
			return okResult(wire, warns...), nil
		case store.StatusFailed:
			code := apperr.CodeExecutionFailed
			if rec.FailureCode != nil && *rec.FailureCode == apperr.CodeSubmissionRejected {
				code = apperr.CodeSubmissionRejected
			}
			return nil, apperr.New(code, "任务执行失败。").WithJobID(jobID)
		case store.StatusUnknown:
			return nil, apperr.New(apperr.CodeJobUnknown, "任务状态不明，请核对远端历史、队列或输出目录。").WithJobID(jobID)
		}

		rem = time.Until(deadline)
		if rem <= 0 {
			return nil, apperr.NewRetryableRead(apperr.CodeWaitTimeout, "等待任务完成超时，任务可能仍在运行，请稍后使用 status 查询。").WithJobID(jobID)
		}
		sleepDur := pollInterval
		if rem < sleepDur {
			sleepDur = rem
		}
		select {
		case <-ctx.Done():
			return nil, apperr.New(apperr.CodeInterrupted, "等待已被用户中断，远端任务未受影响。").WithJobID(jobID)
		case <-time.After(sleepDur):
		}
	}
}

// Fetch executes `starcomfyctl fetch ID [--output DIR]`.
func (a *App) Fetch(ctx context.Context, configOverride, jobID, customOutput string) (*Result, error) {
	if !store.ValidateJobID(jobID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "job_id 格式非法，必须为 32 位小写十六进制。")
	}
	cfg, err := loadConfig(configOverride)
	if err != nil {
		return nil, err
	}

	// Validate output directory boundary BEFORE touching network or creating folders.
	dstDir, err := media.ResolveOutputDir(cfg.Paths.Workspace, cfg.Paths.Outputs, customOutput, jobID)
	if err != nil {
		return nil, err
	}

	st, err := openExistingOrNewStore(ctx, cfg.DBPath, jobID)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	rec, err := st.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	be, err := resolveBoundBackend(cfg, rec)
	if err != nil {
		return nil, err
	}

	rec, err = observeAndPersist(ctx, st, be, rec)
	if err != nil {
		return nil, apperr.As(err).WithJobID(jobID)
	}

	switch rec.Status {
	case store.StatusFailed:
		return nil, apperr.New(apperr.CodeExecutionFailed, "任务已失败，无可取回成品。").WithJobID(jobID)
	case store.StatusUnknown:
		return nil, apperr.New(apperr.CodeJobUnknown, "任务状态不明，请先核对状态。").WithJobID(jobID)
	case store.StatusCompleted:
		if rec.MediaCount == 0 {
			return nil, apperr.New(apperr.CodeNoOutput, "任务已完成但没有生成任何正式媒体输出。").WithJobID(jobID)
		}
	case store.StatusAvailable:
		// Ready to copy from Drive
	default:
		return nil, apperr.NewRetryableRead(apperr.CodeNotReady, fmt.Sprintf("任务当前状态为 %s，尚未产出可取回成品。", rec.Status)).WithJobID(jobID)
	}

	artifacts, err := be.Fetch(ctx, rec, dstDir, st)
	if err != nil {
		return nil, apperr.As(err).WithJobID(jobID)
	}
	if len(artifacts) == 0 {
		return nil, apperr.New(apperr.CodeNoOutput, "没有取回到任何正式媒体成品。").WithJobID(jobID)
	}

	return okResult(map[string]any{
		"job_id":    rec.JobID,
		"status":    rec.Status,
		"artifacts": artifacts,
	}), nil
}

func loadConfig(configOverride string) (*config.Config, error) {
	loc, err := config.ResolveLocations(configOverride)
	if err != nil {
		return nil, err
	}
	return config.Load(loc)
}

func openExistingOrNewStore(ctx context.Context, dbPath, jobID string) (*store.Store, error) {
	if _, statErr := os.Stat(dbPath); os.IsNotExist(statErr) {
		return nil, apperr.New(apperr.CodeJobNotFound, fmt.Sprintf("未找到本地任务: %s", jobID))
	}
	return store.Open(ctx, dbPath)
}

func resolveBoundBackend(cfg *config.Config, rec *store.JobRecord) (backend.Backend, error) {
	curProf, exists := cfg.Profiles[rec.Profile]
	if !exists {
		return nil, apperr.New(apperr.CodeTargetChanged, fmt.Sprintf("原任务绑定的 profile %s 已不存在。", rec.Profile)).WithJobID(rec.JobID)
	}
	if curProf.Backend != rec.ProfileSnapshot.Backend || curProf.TargetIdentity() != rec.ProfileSnapshot.Target {
		return nil, apperr.New(apperr.CodeTargetChanged, fmt.Sprintf("profile %s 的目标地址或后端类型已变更，拒绝跨目标访问历史任务。", rec.Profile)).WithJobID(rec.JobID)
	}
	if curProf.Backend == "drive" {
		return drive.New(curProf.Hub), nil
	}
	client := comfyapi.NewClient(curProf, cfg.Limits.HTTPTimeout)
	return httpapi.New(client), nil
}

func observeAndPersist(ctx context.Context, st *store.Store, be backend.Backend, rec *store.JobRecord) (*store.JobRecord, error) {
	obs, err := be.Observe(ctx, rec)
	if err != nil {
		return nil, err
	}
	count := obs.MediaCount
	return st.UpdateJobState(context.Background(), rec.JobID, store.StateUpdate{
		NewStatus:     obs.Status,
		MediaCount:    &count,
		FailureCode:   obs.FailureCode,
		RemoteOutputs: obs.RemoteOutputs,
		Reason:        obs.Reason,
	})
}

func validatePromptText(text string) error {
	if !utf8.ValidString(text) {
		return apperr.New(apperr.CodeInvalidArgument, "提示词必须是合法的 UTF-8 文本。")
	}
	if strings.ContainsRune(text, 0) {
		return apperr.New(apperr.CodeInvalidArgument, "提示词不能包含空字节 (NUL)。")
	}
	if len(text) > media.MaxTextBytes {
		return apperr.New(apperr.CodeInvalidArgument, "提示词长度不能超过 64 KiB。")
	}
	if strings.TrimSpace(text) == "" {
		return apperr.New(apperr.CodeInvalidArgument, "提示词不能为空或全为空白字符。")
	}
	return nil
}

func validateNegativeText(text string) error {
	if !utf8.ValidString(text) {
		return apperr.New(apperr.CodeInvalidArgument, "--negative 必须是合法的 UTF-8 文本。")
	}
	if strings.ContainsRune(text, 0) {
		return apperr.New(apperr.CodeInvalidArgument, "--negative 不能包含空字节 (NUL)。")
	}
	if len(text) > media.MaxTextBytes {
		return apperr.New(apperr.CodeInvalidArgument, "--negative 长度不能超过 64 KiB。")
	}
	return nil
}

func readValidatedPromptFile(workspace string, inputRoots []string, rawPath string) (string, error) {
	realPath, info, err := media.ResolveInputFile(workspace, inputRoots, rawPath, apperr.CodeInvalidArgument)
	if err != nil {
		return "", err
	}
	// Allow optional 3-byte UTF-8 BOM at beginning of file + up to 64 KiB content.
	maxRead := int64(media.MaxTextBytes + 3)
	if info.Size() <= 0 || info.Size() > maxRead {
		return "", apperr.New(apperr.CodeInvalidArgument, "--prompt-file 为空或超出 64 KiB 限制。")
	}
	f, err := os.Open(realPath)
	if err != nil {
		return "", apperr.New(apperr.CodeInvalidArgument, "无法打开 --prompt-file。").WithCause(err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxRead+1))
	if err != nil || int64(len(raw)) > maxRead {
		return "", apperr.New(apperr.CodeInvalidArgument, "读取 --prompt-file 失败或文件过大。")
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if len(raw) > media.MaxTextBytes {
		return "", apperr.New(apperr.CodeInvalidArgument, "--prompt-file 去除 BOM 后超出 64 KiB 限制。")
	}
	if !utf8.Valid(raw) {
		return "", apperr.New(apperr.CodeInvalidArgument, "--prompt-file 不是合法的 UTF-8 编码。")
	}
	text := string(raw)
	if err := validatePromptText(text); err != nil {
		return "", err
	}
	return text, nil
}
