package catalog

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"starcomfyctl"
	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/media"
	"starcomfyctl/internal/workflow"
)

type presetMeta struct {
	action      string
	model       string
	gpu         string
	isKreaStyle bool
}

var builtinMeta = map[string]presetMeta{
	"flux_gen_a100":    {action: "generate", model: "flux", gpu: "a100"},
	"flux_gen_l4":      {action: "generate", model: "flux", gpu: "l4"},
	"krea2_gen_a100":   {action: "generate", model: "krea2", gpu: "a100"},
	"krea2_gen_l4":     {action: "generate", model: "krea2", gpu: "l4"},
	"krea2_style_a100": {action: "generate", model: "krea2", gpu: "a100", isKreaStyle: true},
	"krea2_style_l4":   {action: "generate", model: "krea2", gpu: "l4", isKreaStyle: true},
	"qwen_edit_a100":   {action: "edit", model: "qwen", gpu: "a100"},
	"qwen_edit_l4":     {action: "edit", model: "qwen", gpu: "l4"},
	"wan22_i2v_a100":   {action: "video", model: "wan22", gpu: "a100"},
	"wan22_i2v_l4":     {action: "video", model: "wan22", gpu: "l4"},
	"wan22_t2v_a100":   {action: "video", model: "wan22", gpu: "a100"},
	"wan22_t2v_l4":     {action: "video", model: "wan22", gpu: "l4"},
}

// Catalog manages the 12 embedded built-in presets and user custom workflows from paths.workflows.
type Catalog struct {
	builtins map[string]*workflow.Spec
}

// LoadBuiltins parses and validates all 12 embedded workflow presets and models.json.
func LoadBuiltins() (*Catalog, error) {
	rawModels, err := starcomfyctl.BundledFS.ReadFile("models.json")
	if err != nil {
		return nil, apperr.New(apperr.CodeInternalError, "无法读取内嵌 models.json。").WithCause(err)
	}
	var manifest map[string]map[string]string
	if err := json.Unmarshal(rawModels, &manifest); err != nil {
		return nil, apperr.New(apperr.CodeInternalError, "解析内嵌 models.json 失败。").WithCause(err)
	}

	builtins := make(map[string]*workflow.Spec, len(builtinMeta))
	for name, meta := range builtinMeta {
		entryMap, ok := manifest[name]
		if !ok {
			return nil, apperr.New(apperr.CodeInternalError, fmt.Sprintf("models.json 缺少预设 %s。", name))
		}
		models := make([]string, 0, len(entryMap))
		for rel := range entryMap {
			models = append(models, rel)
		}
		sort.Strings(models)

		rawGraph, err := starcomfyctl.BundledFS.ReadFile("workflows/" + name + ".json")
		if err != nil {
			return nil, apperr.New(apperr.CodeInternalError, fmt.Sprintf("无法读取内嵌工作流 %s。", name)).WithCause(err)
		}
		spec, err := workflow.ParseAndAnalyze(rawGraph, workflow.ParseOptions{
			Name:        name,
			Action:      meta.action,
			Model:       meta.model,
			GPU:         meta.gpu,
			BuiltIn:     true,
			IsKreaStyle: meta.isKreaStyle,
			Manifest:    models,
		})
		if err != nil {
			return nil, err
		}
		builtins[name] = spec
	}
	return &Catalog{builtins: builtins}, nil
}

// Builtin returns a built-in preset by name.
func (c *Catalog) Builtin(name string) (*workflow.Spec, bool) {
	s, ok := c.builtins[name]
	return s, ok
}

// ValidateActionModelAndImages validates action, model, and image count BEFORE remote GPU probing
// so invalid combinations deterministically exit 2 (INVALID_ARGUMENT) per Contract 1.0 section 4.1.
func ValidateActionModelAndImages(action, model string, imageCount int) (basePreset string, err error) {
	switch action {
	case "generate":
		switch model {
		case "krea2":
			if imageCount == 0 {
				return "krea2_gen", nil
			}
			if imageCount >= 1 && imageCount <= 3 {
				return "krea2_style", nil
			}
			return "", apperr.New(apperr.CodeInvalidArgument, "generate --model krea2 仅支持 0..3 张参考图。")
		case "flux":
			if imageCount != 0 {
				return "", apperr.New(apperr.CodeInvalidArgument, "generate --model flux 不支持输入参考图。")
			}
			return "flux_gen", nil
		default:
			return "", apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("generate 不支持模型 %s (允许 krea2 或 flux)。", model))
		}
	case "edit":
		if model != "qwen" {
			return "", apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("edit 不支持模型 %s (仅允许 qwen)。", model))
		}
		if imageCount != 1 {
			return "", apperr.New(apperr.CodeInvalidArgument, "edit --model qwen 必须提供恰好 1 张输入图。")
		}
		return "qwen_edit", nil
	case "video":
		if model != "wan22" {
			return "", apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("video 不支持模型 %s (仅允许 wan22)。", model))
		}
		if imageCount == 0 {
			return "wan22_t2v", nil
		}
		if imageCount == 1 {
			return "wan22_i2v", nil
		}
		return "", apperr.New(apperr.CodeInvalidArgument, "video --model wan22 仅支持 0 或 1 张输入图。")
	default:
		return "", apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("未知动作: %s", action))
	}
}

// Route selects the built-in workflow for (action, model, imageCount, gpuTier).
func (c *Catalog) Route(action, model string, imageCount int, gpuTier string) (*workflow.Spec, error) {
	base, err := ValidateActionModelAndImages(action, model, imageCount)
	if err != nil {
		return nil, err
	}
	if gpuTier != "l4" && gpuTier != "a100" {
		return nil, apperr.New(apperr.CodeGPUSelectionRequired, "未能确定目标 GPU 档位 (需 l4 或 a100)，请显式选择对应的 Profile。")
	}
	name := base + "_" + gpuTier
	spec, ok := c.builtins[name]
	if !ok {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("未找到内置工作流 %s。", name))
	}
	return spec, nil
}

// LoadAll returns all 12 built-in workflows plus all valid custom workflows in customDir,
// failing with WORKFLOW_INVALID if any custom workflow collides with a built-in preset or is malformed.
func (c *Catalog) LoadAll(customDir string) ([]*workflow.Spec, error) {
	customs, err := c.scanCustomDir(customDir)
	if err != nil {
		return nil, err
	}
	all := make([]*workflow.Spec, 0, len(c.builtins)+len(customs))
	for _, b := range c.builtins {
		all = append(all, b)
	}
	for _, cs := range customs {
		all = append(all, cs)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].Name < all[j].Name
	})
	return all, nil
}

// Lookup resolves a single workflow by name across built-ins and customDir, checking for name collisions.
func (c *Catalog) Lookup(customDir, name string) (*workflow.Spec, error) {
	if !workflow.ValidateName(name) {
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("工作流名称格式非法: %s", name))
	}
	// Always check whether customDir has a colliding file of the same name!
	customCandidate, hasCustomFile, err := findCustomWorkflowFile(customDir, name)
	if err != nil {
		return nil, err
	}
	if builtin, isBuiltin := c.builtins[name]; isBuiltin {
		if hasCustomFile {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流目录存在与内置预设同名的文件 %s.json，禁止覆盖内置图。", name))
		}
		return builtin, nil
	}
	if !hasCustomFile {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("未找到工作流: %s", name))
	}
	return loadCustomFile(name, customCandidate)
}

func (c *Catalog) scanCustomDir(customDir string) (map[string]*workflow.Spec, error) {
	if customDir == "" {
		return nil, nil
	}
	info, err := os.Stat(customDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, apperr.New(apperr.CodePathDenied, "无法访问自定义工作流目录。").WithCause(err)
	}
	if !info.IsDir() {
		return nil, apperr.New(apperr.CodeConfigInvalid, "paths.workflows 必须是目录。")
	}
	realDir, err := media.EvalRealPath(customDir)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(realDir)
	if err != nil {
		return nil, apperr.New(apperr.CodePathDenied, "读取自定义工作流目录失败。").WithCause(err)
	}

	result := make(map[string]*workflow.Spec)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fname := entry.Name()
		if !strings.HasSuffix(strings.ToLower(fname), ".json") {
			continue
		}
		// Require lowercase .json extension
		if !strings.HasSuffix(fname, ".json") {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流扩展名必须为小写 .json: %s", fname))
		}
		stem := strings.TrimSuffix(fname, ".json")
		if !workflow.ValidateName(stem) {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流文件名非法: %s", fname))
		}
		if _, collision := c.builtins[stem]; collision {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流 %s 与内置预设重名。", stem))
		}
		if _, dup := result[stem]; dup {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流 %s 存在名称碰撞。", stem))
		}

		fullPath := filepath.Join(realDir, fname)
		realFile, err := media.EvalRealPath(fullPath)
		if err != nil {
			return nil, err
		}
		if !media.IsWithinDir(realDir, realFile) {
			return nil, apperr.New(apperr.CodePathDenied, fmt.Sprintf("自定义工作流 %s 符号链接越出受信任目录。", fname))
		}

		spec, err := loadCustomFile(stem, realFile)
		if err != nil {
			return nil, err
		}
		result[stem] = spec
	}
	return result, nil
}

func findCustomWorkflowFile(customDir, name string) (string, bool, error) {
	if customDir == "" {
		return "", false, nil
	}
	info, err := os.Stat(customDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, apperr.New(apperr.CodePathDenied, "无法访问自定义工作流目录。").WithCause(err)
	}
	if !info.IsDir() {
		return "", false, apperr.New(apperr.CodeConfigInvalid, "paths.workflows 必须是目录。")
	}
	realDir, err := media.EvalRealPath(customDir)
	if err != nil {
		return "", false, err
	}
	// Scan entries case-sensitively so Windows case-insensitive filesystem cannot mask collisions.
	entries, err := os.ReadDir(realDir)
	if err != nil {
		return "", false, apperr.New(apperr.CodePathDenied, "读取自定义工作流目录失败。").WithCause(err)
	}
	targetFile := name + ".json"
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if entry.Name() == targetFile {
			candidate := filepath.Join(realDir, entry.Name())
			realFile, rErr := media.EvalRealPath(candidate)
			if rErr != nil {
				return "", false, rErr
			}
			if !media.IsWithinDir(realDir, realFile) {
				return "", false, apperr.New(apperr.CodePathDenied, "自定义工作流越出受信任目录边界。")
			}
			return realFile, true, nil
		}
	}
	return "", false, nil
}

func loadCustomFile(name, realFile string) (*workflow.Spec, error) {
	st, err := os.Stat(realFile)
	if err != nil || !st.Mode().IsRegular() {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流 %s 不是普通文件。", name))
	}
	const maxWorkflowBytes = 4 * 1024 * 1024
	if st.Size() <= 0 || st.Size() > maxWorkflowBytes {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("自定义工作流 %s 文件大小无效。", name))
	}
	f, err := os.Open(realFile)
	if err != nil {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("无法打开自定义工作流 %s。", name)).WithCause(err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxWorkflowBytes+1))
	if err != nil || int64(len(raw)) > maxWorkflowBytes {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("读取自定义工作流 %s 失败。", name))
	}
	return workflow.ParseAndAnalyze(raw, workflow.ParseOptions{
		Name:    name,
		Action:  "submit",
		Model:   "custom",
		GPU:     "any",
		BuiltIn: false,
	})
}
