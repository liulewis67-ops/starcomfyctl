package workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"starcomfyctl/internal/apperr"
)

const MaxSeed int64 = 9007199254740991 // 2^53 - 1

var workflowNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// ValidateName checks workflow name syntax per Contract 1.0 section 2.7 (no .json, no path).
func ValidateName(name string) bool {
	if strings.HasSuffix(strings.ToLower(name), ".json") {
		return false
	}
	return workflowNameRe.MatchString(name)
}

var outputNodeClasses = map[string]bool{
	"SaveImage":         true,
	"SaveVideo":         true,
	"SaveAnimatedWEBP":  true,
	"SaveAnimatedPNG":   true,
	"SaveWEBM":          true,
	"VHS_VideoCombine":  true,
}

var latentSizeClasses = map[string]bool{
	"EmptyLatentImage":          true,
	"EmptyFlux2LatentImage":     true,
	"Wan22ImageToVideoLatent":   true,
	"EmptyHunyuanLatentVideo":   true,
	"WanImageToVideo":           true,
	"EmptySD3LatentImage":       true,
	"EmptyMochiLatentVideo":     true,
	"EmptyLTXVLatentVideo":      true,
}

var videoFPSClasses = map[string]bool{
	"CreateVideo":      true,
	"SaveWEBM":         true,
	"VHS_VideoCombine": true,
}

var modelFieldNames = map[string]bool{
	"unet_name":        true,
	"clip_name":        true,
	"clip_name1":       true,
	"clip_name2":       true,
	"vae_name":         true,
	"lora_name":        true,
	"ckpt_name":        true,
	"control_net_name": true,
}

// Node represents a single node in a ComfyUI API prompt graph.
type Node struct {
	ClassType string         `json:"class_type"`
	Inputs    map[string]any `json:"inputs"`
	Meta      *NodeMeta      `json:"_meta,omitempty"`
}

// NodeMeta carries ComfyUI _meta metadata such as node title.
type NodeMeta struct {
	Title string `json:"title,omitempty"`
}

func (n *Node) Title() string {
	if n == nil || n.Meta == nil {
		return ""
	}
	return n.Meta.Title
}

// FieldTarget locates a specific input field on a node.
type FieldTarget struct {
	NodeID string
	Field  string
}

// Spec holds validated structural metadata and injection bindings for a workflow.
type Spec struct {
	Name             string
	Action           string // "generate" | "edit" | "video" | "submit"
	Model            string // "krea2" | "flux" | "qwen" | "wan22" | "custom"
	GPU              string // "l4" | "a100" | "any"
	BuiltIn          bool
	IsKreaStyle      bool
	MinImages        int
	MaxImages        int
	SupportsNegative bool
	SupportsSeed     bool
	Width            *int
	Height           *int
	Frames           *int
	FPS              *int
	Models           []string
	Digest           string

	PromptTarget   FieldTarget
	NegativeTarget *FieldTarget
	ImageNodeIDs   []string
	SeedTargets    []FieldTarget
	RawBytes       []byte
	Nodes          map[string]*Node
}

// Summary matches the Contract 1.0 section 5 `Workflow` wire object.
type Summary struct {
	Name             string `json:"name"`
	Action           string `json:"action"`
	Model            string `json:"model"`
	GPU              string `json:"gpu"`
	MinImages        int    `json:"min_images"`
	MaxImages        int    `json:"max_images"`
	SupportsNegative bool   `json:"supports_negative"`
	SupportsSeed     bool   `json:"supports_seed"`
}

// InspectSummary matches `workflow inspect NAME` output (`Workflow` + `models`).
type InspectSummary struct {
	Summary
	Models []string `json:"models"`
}

func (s *Spec) ToSummary() Summary {
	return Summary{
		Name:             s.Name,
		Action:           s.Action,
		Model:            s.Model,
		GPU:              s.GPU,
		MinImages:        s.MinImages,
		MaxImages:        s.MaxImages,
		SupportsNegative: s.SupportsNegative,
		SupportsSeed:     s.SupportsSeed,
	}
}

func (s *Spec) ToInspectSummary() InspectSummary {
	models := s.Models
	if models == nil {
		models = []string{}
	}
	return InspectSummary{
		Summary: s.ToSummary(),
		Models:  models,
	}
}

// ParseOptions configures metadata for built-in vs custom workflows.
type ParseOptions struct {
	Name        string
	Action      string
	Model       string
	GPU         string
	BuiltIn     bool
	IsKreaStyle bool
	Manifest    []string // Optional model relative paths from models.json
}

// ParseAndAnalyze parses a ComfyUI API JSON graph, verifies DAG & references, and extracts bindings.
func ParseAndAnalyze(raw []byte, opts ParseOptions) (*Spec, error) {
	if !ValidateName(opts.Name) {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流名称非法: %s", opts.Name))
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var top map[string]json.RawMessage
	if err := dec.Decode(&top); err != nil || len(top) == 0 {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 不是有效的 API JSON 对象。", opts.Name))
	}
	// Reject trailing tokens
	if dec.More() {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s JSON 包含多余内容。", opts.Name))
	}

	// Reject ComfyUI UI canvas JSON containing a top-level "nodes" array.
	if rawNodes, hasNodesKey := top["nodes"]; hasNodesKey {
		trimmed := bytes.TrimSpace(rawNodes)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 是画布格式 (含 nodes 数组)，必须使用 ComfyUI API 图格式。", opts.Name))
		}
	}

	nodes := make(map[string]*Node, len(top))
	nodeIDs := make([]string, 0, len(top))
	for id, rawNode := range top {
		if strings.TrimSpace(id) == "" {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, "工作流包含空节点 ID。")
		}
		n, err := decodeStrictNode(id, rawNode)
		if err != nil {
			return nil, err
		}
		nodes[id] = n
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	// Validate references, value types, output nodes, and DAG acyclicity.
	adj := make(map[string][]string, len(nodes))
	hasSaveNode := false
	for _, id := range nodeIDs {
		n := nodes[id]
		if outputNodeClasses[n.ClassType] {
			hasSaveNode = true
		}
		for field, val := range n.Inputs {
			switch tv := val.(type) {
			case []any:
				if len(tv) != 2 {
					return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 连接格式非法。", id, field))
				}
				srcID, ok := tv[0].(string)
				if !ok || srcID == "" {
					return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 上游节点编号必须是字符串。", id, field))
				}
				if _, exists := nodes[srcID]; !exists {
					return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 引用了不存在的节点 %s。", id, field, srcID))
				}
				slotIdx, ok := asNonNegInt(tv[1])
				if !ok || slotIdx < 0 {
					return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 输出槽序号非法。", id, field))
				}
				adj[srcID] = append(adj[srcID], id)
			case map[string]any:
				return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 不支持嵌套对象输入。", id, field))
			}
		}
	}

	if !hasSaveNode {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 缺少正式保存节点 (SaveImage / SaveVideo)。", opts.Name))
	}

	if hasCycle(nodeIDs, adj) {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 存在节点环路。", opts.Name))
	}

	// Bind PROMPT
	promptTarget, err := resolvePromptTarget(opts.Name, nodeIDs, nodes)
	if err != nil {
		return nil, err
	}

	// Bind NEG
	negTarget, err := resolveNegativeTarget(opts.Name, nodeIDs, nodes)
	if err != nil {
		return nil, err
	}

	// Bind IMAGE_1..N
	imageNodeIDs, minImages, maxImages, err := resolveImageBindings(opts, nodeIDs, nodes)
	if err != nil {
		return nil, err
	}

	// Bind seed / noise_seed (skipping add_noise == "disable")
	seedTargets := resolveSeedTargets(nodeIDs, nodes)

	// Extract media dimensions / video length / fps
	width, height, frames, fps := extractMediaParams(nodeIDs, nodes)

	// Extract models
	models, err := resolveModels(opts, nodeIDs, nodes)
	if err != nil {
		return nil, err
	}

	sum := sha256.Sum256(raw)
	return &Spec{
		Name:             opts.Name,
		Action:           opts.Action,
		Model:            opts.Model,
		GPU:              opts.GPU,
		BuiltIn:          opts.BuiltIn,
		IsKreaStyle:      opts.IsKreaStyle,
		MinImages:        minImages,
		MaxImages:        maxImages,
		SupportsNegative: negTarget != nil,
		SupportsSeed:     len(seedTargets) > 0,
		Width:            width,
		Height:           height,
		Frames:           frames,
		FPS:              fps,
		Models:           models,
		Digest:           hex.EncodeToString(sum[:]),
		PromptTarget:     promptTarget,
		NegativeTarget:   negTarget,
		ImageNodeIDs:     imageNodeIDs,
		SeedTargets:      seedTargets,
		RawBytes:         append([]byte(nil), raw...),
		Nodes:            nodes,
	}, nil
}

func decodeStrictNode(id string, raw json.RawMessage) (*Node, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 不是 JSON 对象。", id))
	}
	rawClass, ok := obj["class_type"]
	if !ok {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 缺少 class_type。", id))
	}
	var classType string
	if err := json.Unmarshal(rawClass, &classType); err != nil || strings.TrimSpace(classType) == "" {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 的 class_type 无效。", id))
	}
	rawInputs, ok := obj["inputs"]
	if !ok {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 缺少 inputs 对象。", id))
	}
	inDec := json.NewDecoder(bytes.NewReader(rawInputs))
	inDec.UseNumber()
	var inputs map[string]any
	if err := inDec.Decode(&inputs); err != nil || inputs == nil {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 的 inputs 必须是对象。", id))
	}

	var meta *NodeMeta
	if rawMeta, hasMeta := obj["_meta"]; hasMeta && len(bytes.TrimSpace(rawMeta)) > 0 && string(bytes.TrimSpace(rawMeta)) != "null" {
		var m NodeMeta
		if err := json.Unmarshal(rawMeta, &m); err != nil {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 的 _meta 无效。", id))
		}
		meta = &m
	}
	return &Node{
		ClassType: classType,
		Inputs:    inputs,
		Meta:      meta,
	}, nil
}

func hasCycle(nodeIDs []string, adj map[string][]string) bool {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(nodeIDs))
	var dfs func(u string) bool
	dfs = func(u string) bool {
		color[u] = gray
		for _, v := range adj[u] {
			if color[v] == gray {
				return true
			}
			if color[v] == white && dfs(v) {
				return true
			}
		}
		color[u] = black
		return false
	}
	for _, id := range nodeIDs {
		if color[id] == white && dfs(id) {
			return true
		}
	}
	return false
}

func extractTextField(id string, n *Node) (string, error) {
	_, hasText := n.Inputs["text"]
	_, hasPrompt := n.Inputs["prompt"]
	if hasText && hasPrompt {
		return "", apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 同时包含 text 和 prompt 字段，存在绑定歧义。", id))
	}
	var key string
	switch {
	case hasText:
		key = "text"
	case hasPrompt:
		key = "prompt"
	default:
		return "", apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 缺少可注入的 text 或 prompt 字段。", id))
	}
	if _, ok := n.Inputs[key].(string); !ok {
		return "", apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s.%s 不是直值字符串 (若为上游连接，请将源节点标题标为 PROMPT/NEG)。", id, key))
	}
	return key, nil
}

func resolvePromptTarget(wfName string, nodeIDs []string, nodes map[string]*Node) (FieldTarget, error) {
	var titled []string
	for _, id := range nodeIDs {
		if nodes[id].Title() == "PROMPT" {
			titled = append(titled, id)
		}
	}
	if len(titled) > 1 {
		return FieldTarget{}, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 包含多个 PROMPT 标题节点。", wfName))
	}
	if len(titled) == 1 {
		id := titled[0]
		field, err := extractTextField(id, nodes[id])
		if err != nil {
			return FieldTarget{}, err
		}
		return FieldTarget{NodeID: id, Field: field}, nil
	}

	// Fallback: allow inference ONLY when there is a single unambiguous text/prompt literal node.
	var candidates []FieldTarget
	for _, id := range nodeIDs {
		n := nodes[id]
		if n.Title() == "NEG" {
			continue
		}
		for _, key := range []string{"text", "prompt"} {
			if val, exists := n.Inputs[key]; exists {
				if _, isStr := val.(string); isStr {
					candidates = append(candidates, FieldTarget{NodeID: id, Field: key})
				}
			}
		}
	}
	if len(candidates) != 1 {
		return FieldTarget{}, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 缺少唯一的 PROMPT 绑定节点。", wfName))
	}
	return candidates[0], nil
}

func resolveNegativeTarget(wfName string, nodeIDs []string, nodes map[string]*Node) (*FieldTarget, error) {
	var titled []string
	for _, id := range nodeIDs {
		if nodes[id].Title() == "NEG" {
			titled = append(titled, id)
		}
	}
	if len(titled) > 1 {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("工作流 %s 包含多个 NEG 标题节点。", wfName))
	}
	if len(titled) == 0 {
		return nil, nil
	}
	id := titled[0]
	field, err := extractTextField(id, nodes[id])
	if err != nil {
		return nil, err
	}
	return &FieldTarget{NodeID: id, Field: field}, nil
}

func resolveImageBindings(opts ParseOptions, nodeIDs []string, nodes map[string]*Node) ([]string, int, int, error) {
	var loadNodes []string
	for _, id := range nodeIDs {
		n := nodes[id]
		if n.ClassType == "LoadImage" {
			imgVal, ok := n.Inputs["image"]
			if !ok {
				return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("LoadImage 节点 %s 缺少 image 字段。", id))
			}
			if _, isStr := imgVal.(string); !isStr {
				return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("LoadImage 节点 %s.image 必须是文件名字符串。", id))
			}
			loadNodes = append(loadNodes, id)
		}
	}

	if len(loadNodes) == 0 {
		if opts.IsKreaStyle {
			return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, "Krea 风格预设缺少 LoadImage 节点。")
		}
		return nil, 0, 0, nil
	}

	if len(loadNodes) == 1 {
		id := loadNodes[0]
		title := nodes[id].Title()
		if title != "" && title != "IMAGE_1" && title != "LoadImage" {
			return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("LoadImage 节点 %s 标题 %s 无法唯一定位为 IMAGE_1。", id, title))
		}
		if opts.IsKreaStyle {
			// Verify TextEncodeQwenImageEditPlus node exists for multi-reference expansion.
			foundQwen := false
			for _, nid := range nodeIDs {
				if nodes[nid].ClassType == "TextEncodeQwenImageEditPlus" {
					foundQwen = true
					break
				}
			}
			if !foundQwen {
				return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, "Krea 风格预设缺少 TextEncodeQwenImageEditPlus 节点。")
			}
			return []string{id}, 1, 3, nil
		}
		return []string{id}, 1, 1, nil
	}

	// Multiple LoadImage nodes require explicit unambiguous titles IMAGE_1 .. IMAGE_N.
	byIndex := make(map[int]string, len(loadNodes))
	for _, id := range loadNodes {
		title := nodes[id].Title()
		if !strings.HasPrefix(title, "IMAGE_") {
			return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("多图工作流 %s 的 LoadImage 节点 %s 必须标注 IMAGE_1..N 标题。", opts.Name, id))
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(title, "IMAGE_"))
		if err != nil || idx < 1 || idx > len(loadNodes) {
			return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("多图工作流 %s 的图片标题 %s 序号越界。", opts.Name, title))
		}
		if _, dup := byIndex[idx]; dup {
			return nil, 0, 0, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("多图工作流 %s 存在重复的 %s 标题。", opts.Name, title))
		}
		byIndex[idx] = id
	}
	ordered := make([]string, len(loadNodes))
	for i := 1; i <= len(loadNodes); i++ {
		ordered[i-1] = byIndex[i]
	}
	return ordered, len(ordered), len(ordered), nil
}

func resolveSeedTargets(nodeIDs []string, nodes map[string]*Node) []FieldTarget {
	var targets []FieldTarget
	for _, id := range nodeIDs {
		n := nodes[id]
		if addNoise, ok := n.Inputs["add_noise"].(string); ok && addNoise == "disable" {
			continue
		}
		for _, key := range []string{"seed", "noise_seed"} {
			val, exists := n.Inputs[key]
			if !exists {
				continue
			}
			if _, ok := asNonNegInt(val); ok {
				targets = append(targets, FieldTarget{NodeID: id, Field: key})
			}
		}
	}
	return targets
}

func extractMediaParams(nodeIDs []string, nodes map[string]*Node) (width, height, frames, fps *int) {
	var sizeMatches [][2]int
	var frameMatches []int
	var fpsMatches []int

	for _, id := range nodeIDs {
		n := nodes[id]
		if latentSizeClasses[n.ClassType] {
			w, wOK := asPositiveInt(n.Inputs["width"])
			h, hOK := asPositiveInt(n.Inputs["height"])
			if wOK && hOK {
				sizeMatches = append(sizeMatches, [2]int{w, h})
			}
			if l, lOK := asPositiveInt(n.Inputs["length"]); lOK {
				frameMatches = append(frameMatches, l)
			}
		}
		if videoFPSClasses[n.ClassType] {
			if f, fOK := asPositiveInt(n.Inputs["fps"]); fOK {
				fpsMatches = append(fpsMatches, f)
			} else if f, fOK := asPositiveInt(n.Inputs["frame_rate"]); fOK {
				fpsMatches = append(fpsMatches, f)
			}
		}
	}

	if len(sizeMatches) == 1 {
		w, h := sizeMatches[0][0], sizeMatches[0][1]
		width, height = &w, &h
	}
	if len(frameMatches) == 1 {
		f := frameMatches[0]
		frames = &f
	}
	if len(fpsMatches) == 1 {
		f := fpsMatches[0]
		fps = &f
	}
	return width, height, frames, fps
}

func resolveModels(opts ParseOptions, nodeIDs []string, nodes map[string]*Node) ([]string, error) {
	graphModelFiles := make(map[string]struct{})
	for _, id := range nodeIDs {
		n := nodes[id]
		for field, val := range n.Inputs {
			s, ok := val.(string)
			if !ok || s == "" {
				continue
			}
			if modelFieldNames[field] || hasModelExtension(s) {
				graphModelFiles[s] = struct{}{}
			}
		}
	}

	if opts.BuiltIn {
		if len(opts.Manifest) == 0 {
			return nil, apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("内置工作流 %s 缺少 models.json 清单记录。", opts.Name))
		}
		manifestCopy := make([]string, len(opts.Manifest))
		copy(manifestCopy, opts.Manifest)
		sort.Strings(manifestCopy)
		return manifestCopy, nil
	}

	out := make([]string, 0, len(graphModelFiles))
	for m := range graphModelFiles {
		out = append(out, m)
	}
	sort.Strings(out)
	return out, nil
}

func hasModelExtension(s string) bool {
	lower := strings.ToLower(s)
	for _, ext := range []string{".safetensors", ".ckpt", ".pt", ".pth", ".gguf", ".bin"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func asNonNegInt(v any) (int, bool) {
	switch tv := v.(type) {
	case json.Number:
		if i, err := tv.Int64(); err == nil && i >= 0 {
			return int(i), true
		}
		if f, err := tv.Float64(); err == nil && f >= 0 && float64(int64(f)) == f {
			return int(f), true
		}
	case int:
		return tv, tv >= 0
	case int64:
		return int(tv), tv >= 0
	case float64:
		if tv >= 0 && float64(int64(tv)) == tv {
			return int(tv), true
		}
	}
	return 0, false
}

func asPositiveInt(v any) (int, bool) {
	n, ok := asNonNegInt(v)
	return n, ok && n > 0
}

// InjectParams specifies runtime values injected into a cloned workflow graph for HTTP submission.
type InjectParams struct {
	Prompt      string
	HasNegative bool
	Negative    string
	Seed        *int64
	ImageRefs   []string // Uploaded ComfyUI image references in input order
}

// InstantiateGraph deep-copies the template graph and injects prompt, negative, seed, and uploaded image references.
func (s *Spec) InstantiateGraph(p InjectParams) (map[string]any, error) {
	if len(p.ImageRefs) < s.MinImages || len(p.ImageRefs) > s.MaxImages {
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("工作流 %s 需要 %d..%d 张输入图，实际提供 %d 张。", s.Name, s.MinImages, s.MaxImages, len(p.ImageRefs)))
	}
	if p.HasNegative && !s.SupportsNegative {
		return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 不支持负向提示词参数 (--negative)。", s.Name))
	}
	if p.Seed != nil && !s.SupportsSeed {
		return nil, apperr.New(apperr.CodeUnsupportedCapability, fmt.Sprintf("工作流 %s 不包含可写入的种子节点。", s.Name))
	}

	// Re-decode RawBytes into a fresh mutable map to guarantee zero shared references.
	dec := json.NewDecoder(bytes.NewReader(s.RawBytes))
	dec.UseNumber()
	var graph map[string]map[string]any
	if err := dec.Decode(&graph); err != nil {
		return nil, apperr.New(apperr.CodeWorkflowInvalid, "克隆工作流图失败。").WithCause(err)
	}

	// Inject prompt
	if err := setDirectField(graph, s.PromptTarget.NodeID, s.PromptTarget.Field, p.Prompt); err != nil {
		return nil, err
	}

	// Inject negative only when explicitly supplied by user
	if p.HasNegative && s.NegativeTarget != nil {
		if err := setDirectField(graph, s.NegativeTarget.NodeID, s.NegativeTarget.Field, p.Negative); err != nil {
			return nil, err
		}
	}

	// Inject seed into active noise-adding sampler/noise nodes only
	if p.Seed != nil && s.SupportsSeed {
		for _, target := range s.SeedTargets {
			if err := setDirectField(graph, target.NodeID, target.Field, *p.Seed); err != nil {
				return nil, err
			}
		}
	}

	// Inject images
	if len(p.ImageRefs) > 0 {
		if s.IsKreaStyle {
			if err := setDirectField(graph, s.ImageNodeIDs[0], "image", p.ImageRefs[0]); err != nil {
				return nil, err
			}
			if len(p.ImageRefs) > 1 {
				if err := appendKreaStyleImages(graph, p.ImageRefs); err != nil {
					return nil, err
				}
			}
		} else {
			for i, ref := range p.ImageRefs {
				if err := setDirectField(graph, s.ImageNodeIDs[i], "image", ref); err != nil {
					return nil, err
				}
			}
		}
	}

	out := make(map[string]any, len(graph))
	for k, v := range graph {
		out[k] = v
	}
	return out, nil
}

func setDirectField(graph map[string]map[string]any, nodeID, field string, value any) error {
	node, ok := graph[nodeID]
	if !ok {
		return apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("未找到节点 %s。", nodeID))
	}
	inputs, ok := node["inputs"].(map[string]any)
	if !ok {
		return apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("节点 %s 缺少 inputs。", nodeID))
	}
	// Never overwrite a node link array with a scalar value.
	if existing, exists := inputs[field]; exists {
		if _, isLink := existing.([]any); isLink {
			return apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("禁止将节点 %s.%s 的连接数组替换为直值。", nodeID, field))
		}
	}
	inputs[field] = value
	return nil
}

func appendKreaStyleImages(graph map[string]map[string]any, refs []string) error {
	maxID := 0
	var qwenInputs map[string]any
	for id, node := range graph {
		if n, err := strconv.Atoi(id); err == nil && n > maxID {
			maxID = n
		}
		if ct, _ := node["class_type"].(string); ct == "TextEncodeQwenImageEditPlus" {
			if in, ok := node["inputs"].(map[string]any); ok {
				qwenInputs = in
			}
		}
	}
	if qwenInputs == nil {
		return apperr.New(apperr.CodeWorkflowInvalid, "Krea 风格图缺少 TextEncodeQwenImageEditPlus 节点。")
	}

	for i := 2; i <= len(refs); i++ {
		maxID++
		newID := strconv.Itoa(maxID)
		graph[newID] = map[string]any{
			"class_type": "LoadImage",
			"inputs": map[string]any{
				"image": refs[i-1],
			},
			"_meta": map[string]any{
				"title": fmt.Sprintf("IMAGE_%d", i),
			},
		}
		qwenInputs[fmt.Sprintf("image%d", i)] = []any{newID, 0}
	}
	return nil
}

// ValidateAgainstObjectInfo checks that every node class_type exists in ComfyUI /object_info
// and that model weights & enum fields are present on the target server.
func (s *Spec) ValidateAgainstObjectInfo(catalog map[string]any) error {
	if len(catalog) == 0 {
		return apperr.New(apperr.CodeWorkflowInvalid, "远端 /object_info 返回空节点目录。")
	}

	nodeIDs := make([]string, 0, len(s.Nodes))
	for id := range s.Nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	for _, id := range nodeIDs {
		n := s.Nodes[id]
		rawMeta, exists := catalog[n.ClassType]
		if !exists {
			return apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("远端 ComfyUI 缺少节点类型: %s", n.ClassType))
		}
		metaMap, ok := rawMeta.(map[string]any)
		if !ok {
			continue
		}
		inputSec, _ := metaMap["input"].(map[string]any)
		if inputSec == nil {
			continue
		}

		for field, val := range n.Inputs {
			strVal, isStr := val.(string)
			if !isStr {
				continue
			}
			// LoadImage.image gets replaced at runtime with the newly uploaded image filename.
			if n.ClassType == "LoadImage" && field == "image" {
				continue
			}
			allowed, hasEnum := lookupAllowedEnum(inputSec, field)
			if !hasEnum || len(allowed) == 0 {
				continue
			}
			if !matchesAllowedOption(strVal, allowed, modelFieldNames[field]) {
				if modelFieldNames[field] || hasModelExtension(strVal) {
					return apperr.New(apperr.CodeModelMissing, fmt.Sprintf("远端缺少所需模型权重: %s (%s.%s)", strVal, n.ClassType, field))
				}
				return apperr.New(apperr.CodeWorkflowInvalid, fmt.Sprintf("远端节点 %s.%s 不支持枚举值: %s", n.ClassType, field, strVal))
			}
		}
	}
	return nil
}

func lookupAllowedEnum(inputSec map[string]any, field string) ([]string, bool) {
	for _, groupKey := range []string{"required", "optional"} {
		grp, ok := inputSec[groupKey].(map[string]any)
		if !ok {
			continue
		}
		rawSpec, exists := grp[field]
		if !exists {
			continue
		}
		specArr, ok := rawSpec.([]any)
		if !ok || len(specArr) == 0 {
			return nil, false
		}
		// Classic ComfyUI format: [ ["opt1", "opt2", ...], {...} ]
		if optsArr, ok := specArr[0].([]any); ok {
			out := make([]string, 0, len(optsArr))
			for _, item := range optsArr {
				s, ok := item.(string)
				if !ok {
					return nil, false
				}
				out = append(out, s)
			}
			return out, true
		}
		// Newer ComfyUI COMBO format: [ "COMBO", { "options": ["opt1", ...] } ]
		if typeName, ok := specArr[0].(string); ok && typeName == "COMBO" && len(specArr) >= 2 {
			if cfgMap, ok := specArr[1].(map[string]any); ok {
				if optsArr, ok := cfgMap["options"].([]any); ok {
					out := make([]string, 0, len(optsArr))
					for _, item := range optsArr {
						if s, ok := item.(string); ok {
							out = append(out, s)
						}
					}
					return out, true
				}
			}
		}
		return nil, false
	}
	return nil, false
}

func matchesAllowedOption(target string, allowed []string, isModel bool) bool {
	normTarget := strings.ReplaceAll(target, `\`, "/")
	for _, opt := range allowed {
		if opt == target {
			return true
		}
		if isModel {
			normOpt := strings.ReplaceAll(opt, `\`, "/")
			if normOpt == normTarget || strings.HasSuffix(normOpt, "/"+normTarget) {
				return true
			}
		}
	}
	return false
}
