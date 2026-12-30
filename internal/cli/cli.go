package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"starcomfyctl/internal/app"
	"starcomfyctl/internal/apperr"
)

var (
	decimalIntRe = regexp.MustCompile(`^-?[0-9]+$`)
	timeoutSecRe = regexp.MustCompile(`^[1-9][0-9]*s$`)
)

// Execute parses args strictly according to CLI Contract 1.0, executes the command,
// writes single-line LF JSON (when --json is active) or human text, and returns the process exit code.
func Execute(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	wantJSON := hasStandaloneJSONFlag(args)
	helpTree := buildHelpTree(stdout)

	inv, parseErr := parseInvocation(args)
	if parseErr != nil {
		return renderError(parseErr, wantJSON, stdout, stderr)
	}

	if inv.help {
		// Contract 2.2: --help combined with --json MUST exit 2 (INVALID_ARGUMENT).
		if inv.json || wantJSON {
			return renderError(
				apperr.New(apperr.CodeInvalidArgument, "--help/-h 不能与 --json 同时使用；机器能力发现请用 version、workflow list 或 workflow inspect。"),
				true, stdout, stderr,
			)
		}
		targetCmd := findHelpTarget(helpTree, inv.commandPath)
		_ = targetCmd.Help()
		return apperr.ExitOK
	}

	svc, initErr := app.New()
	if initErr != nil {
		return renderError(initErr, inv.json, stdout, stderr)
	}

	res, runErr := dispatch(ctx, svc, inv)
	if runErr != nil {
		return renderError(runErr, inv.json, stdout, stderr)
	}
	return renderSuccess(res, inv.json, stdout)
}

func hasStandaloneJSONFlag(args []string) bool {
	for _, a := range args {
		if a == "--json" {
			return true
		}
	}
	return false
}

type flagKind int

const (
	flagBool flagKind = iota
	flagScalar
	flagRepeatable
)

type cmdSpec struct {
	allowProfile bool
	minArgs      int
	maxArgs      int
	flags        map[string]flagKind
}

var submitFlags = map[string]flagKind{
	"--prompt":      flagScalar,
	"--prompt-file": flagScalar,
	"--image":       flagRepeatable,
	"--negative":    flagScalar,
	"--seed":        flagScalar,
	"--request-id":  flagScalar,
	"--dry-run":     flagBool,
}

func withExtraFlags(base map[string]flagKind, extra map[string]flagKind) map[string]flagKind {
	m := make(map[string]flagKind, len(base)+len(extra))
	for k, v := range base {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

var commandSpecs = map[string]cmdSpec{
	"version":           {allowProfile: false, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"init":              {allowProfile: false, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"doctor":            {allowProfile: true, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"profile list":      {allowProfile: false, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"profile show":      {allowProfile: true, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"profile use":       {allowProfile: false, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{}},
	"workflow list":     {allowProfile: true, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{}},
	"workflow inspect":  {allowProfile: true, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{}},
	"workflow validate": {allowProfile: true, minArgs: 0, maxArgs: 1, flags: map[string]flagKind{}},
	"generate":          {allowProfile: true, minArgs: 0, maxArgs: 0, flags: withExtraFlags(submitFlags, map[string]flagKind{"--model": flagScalar})},
	"edit":              {allowProfile: true, minArgs: 0, maxArgs: 0, flags: withExtraFlags(submitFlags, map[string]flagKind{"--model": flagScalar})},
	"video":             {allowProfile: true, minArgs: 0, maxArgs: 0, flags: withExtraFlags(submitFlags, map[string]flagKind{"--model": flagScalar})},
	"submit":            {allowProfile: true, minArgs: 0, maxArgs: 0, flags: withExtraFlags(submitFlags, map[string]flagKind{"--workflow": flagScalar})},
	"jobs list":         {allowProfile: false, minArgs: 0, maxArgs: 0, flags: map[string]flagKind{"--request-id": flagScalar, "--limit": flagScalar}},
	"jobs show":         {allowProfile: false, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{}},
	"status":            {allowProfile: false, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{}},
	"wait":              {allowProfile: false, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{"--timeout": flagScalar, "--wait-for-output": flagBool}},
	"fetch":             {allowProfile: false, minArgs: 1, maxArgs: 1, flags: map[string]flagKind{"--output": flagScalar}},
}

var parentCommands = map[string]bool{
	"profile":  true,
	"workflow": true,
	"jobs":     true,
}

var globalFlags = map[string]flagKind{
	"--config":   flagScalar,
	"--profile":  flagScalar,
	"--json":     flagBool,
	"--no-input": flagBool,
	"--help":     flagBool,
	"-h":         flagBool,
}

type invocation struct {
	commandKey  string
	commandPath []string
	positionals []string
	scalars     map[string]string
	seen        map[string]bool
	images      []string
	json        bool
	noInput     bool
	help        bool
}

func parseInvocation(args []string) (*invocation, error) {
	inv := &invocation{
		scalars: make(map[string]string),
		seen:    make(map[string]bool),
	}
	if len(args) == 0 {
		return nil, apperr.New(apperr.CodeInvalidArgument, "缺少子命令，运行 starcomfyctl --help 查看可用命令。")
	}

	// Phase 1: locate COMMAND (and SUBCOMMAND for profile/workflow/jobs) while accepting global flags before/between them.
	i := 0
	for i < len(args) && len(inv.commandPath) < 2 {
		tok := args[i]
		if len(inv.commandPath) == 1 && !parentCommands[inv.commandPath[0]] {
			break
		}

		if strings.HasPrefix(tok, "-") {
			consumed, err := consumeFlag(args, i, globalFlags, inv)
			if err != nil {
				return nil, err
			}
			i += consumed
			continue
		}

		inv.commandPath = append(inv.commandPath, tok)
		i++
		if len(inv.commandPath) == 1 && !parentCommands[tok] {
			break
		}
	}

	// Allow `starcomfyctl --help` or `starcomfyctl profile --help` when no --json is present.
	if inv.seen["--help"] || inv.seen["-h"] {
		inv.help = true
		// Still scan remaining tokens so `starcomfyctl --help --unknown` or `--help --json` is caught!
	}

	if len(inv.commandPath) == 0 {
		if inv.help {
			inv.json = inv.seen["--json"]
			return inv, nil
		}
		return nil, apperr.New(apperr.CodeInvalidArgument, "缺少子命令。")
	}

	if parentCommands[inv.commandPath[0]] && len(inv.commandPath) == 1 {
		if inv.help {
			// Consume any remaining global flags after `profile --help`
			for i < len(args) {
				consumed, err := consumeFlag(args, i, globalFlags, inv)
				if err != nil {
					return nil, err
				}
				i += consumed
			}
			inv.json = inv.seen["--json"]
			return inv, nil
		}
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("%s 需要指定子命令。", inv.commandPath[0]))
	}

	cmdKey := strings.Join(inv.commandPath, " ")
	spec, exists := commandSpecs[cmdKey]
	if !exists {
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("未知命令: %s", cmdKey))
	}

	allowed := withExtraFlags(globalFlags, spec.flags)

	// Phase 2: parse all remaining flags and positional arguments for this command.
	for i < len(args) {
		tok := args[i]
		if strings.HasPrefix(tok, "-") && tok != "-" {
			consumed, err := consumeFlag(args, i, allowed, inv)
			if err != nil {
				return nil, err
			}
			i += consumed
			continue
		}
		if tok == "-" {
			return nil, apperr.New(apperr.CodeInvalidArgument, "不支持标准输入占位符 '-'。")
		}
		inv.positionals = append(inv.positionals, tok)
		i++
	}

	inv.json = inv.seen["--json"]
	inv.noInput = inv.seen["--no-input"] || inv.json
	inv.help = inv.seen["--help"] || inv.seen["-h"]
	inv.commandKey = cmdKey

	if inv.help {
		return inv, nil
	}

	if inv.seen["--profile"] && !spec.allowProfile {
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("命令 %s 不接受 --profile 选项。", cmdKey))
	}

	if len(inv.positionals) < spec.minArgs || len(inv.positionals) > spec.maxArgs {
		return nil, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("命令 %s 位置参数数量不正确。", cmdKey))
	}

	return inv, nil
}

func consumeFlag(args []string, idx int, allowed map[string]flagKind, inv *invocation) (int, error) {
	tok := args[idx]
	if tok == "--" {
		return 0, apperr.New(apperr.CodeInvalidArgument, "不支持 '--' 参数分隔符。")
	}

	name := tok
	hasEq := false
	eqVal := ""
	if strings.HasPrefix(tok, "--") {
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			name = tok[:eq]
			hasEq = true
			eqVal = tok[eq+1:]
		}
	}

	kind, ok := allowed[name]
	if !ok {
		return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("未知或当前命令不支持的选项: %s", name))
	}

	// Normalize -h and --help as the same boolean help flag so `-h --help` is also rejected as duplicate scalar.
	canonicalName := name
	if canonicalName == "-h" {
		canonicalName = "--help"
	}

	switch kind {
	case flagBool:
		if hasEq {
			return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("布尔标志 %s 仅按出现与否解析，不接受赋值。", name))
		}
		if inv.seen[canonicalName] {
			return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("禁止重复指定选项: %s", name))
		}
		inv.seen[canonicalName] = true
		return 1, nil

	case flagScalar:
		if inv.seen[canonicalName] {
			return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("禁止重复指定标量选项: %s", name))
		}
		var val string
		consumed := 1
		if hasEq {
			val = eqVal
		} else {
			if idx+1 >= len(args) {
				return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("选项 %s 缺少参数值。", name))
			}
			val = args[idx+1]
			consumed = 2
		}
		inv.seen[canonicalName] = true
		inv.scalars[canonicalName] = val
		return consumed, nil

	case flagRepeatable:
		var val string
		consumed := 1
		if hasEq {
			val = eqVal
		} else {
			if idx+1 >= len(args) {
				return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("选项 %s 缺少参数值。", name))
			}
			val = args[idx+1]
			consumed = 2
		}
		inv.seen[canonicalName] = true
		inv.images = append(inv.images, val)
		return consumed, nil
	}

	return 0, apperr.New(apperr.CodeInvalidArgument, fmt.Sprintf("无法解析选项: %s", tok))
}

func dispatch(ctx context.Context, svc *app.App, inv *invocation) (*app.Result, error) {
	cfgPath := inv.scalars["--config"]
	if inv.seen["--config"] && strings.TrimSpace(cfgPath) == "" {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--config 路径不能为空。")
	}
	prof := inv.scalars["--profile"]
	if inv.seen["--profile"] && strings.TrimSpace(prof) == "" {
		return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称不能为空。")
	}

	switch inv.commandKey {
	case "version":
		return svc.Version()
	case "init":
		return svc.Init(cfgPath)
	case "doctor":
		if prof != "" {
			if _, err := app.ValidateSubmitSyntax(app.SubmitCommandOptions{
				CLIProfile: prof,
				Action:     "generate",
				HasPrompt:  true,
				Prompt:     "x",
			}); err != nil {
				return nil, err
			}
		}
		return svc.Doctor(ctx, cfgPath, prof)
	case "profile list":
		return svc.ProfileList(cfgPath)
	case "profile show":
		if prof != "" && !isValidASCIIProfileArg(prof) {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称格式非法。")
		}
		return svc.ProfileShow(cfgPath, prof)
	case "profile use":
		return svc.ProfileUse(cfgPath, inv.positionals[0])
	case "workflow list":
		if prof != "" && !isValidASCIIProfileArg(prof) {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称格式非法。")
		}
		return svc.WorkflowList(cfgPath, prof)
	case "workflow inspect":
		if prof != "" && !isValidASCIIProfileArg(prof) {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称格式非法。")
		}
		return svc.WorkflowInspect(cfgPath, prof, inv.positionals[0])
	case "workflow validate":
		if prof != "" && !isValidASCIIProfileArg(prof) {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--profile 名称格式非法。")
		}
		wfName := ""
		if len(inv.positionals) == 1 {
			wfName = inv.positionals[0]
		}
		return svc.WorkflowValidate(ctx, cfgPath, prof, wfName)

	case "generate", "edit", "video", "submit":
		var seedVal int64
		if inv.seen["--seed"] {
			rawSeed := inv.scalars["--seed"]
			if !decimalIntRe.MatchString(rawSeed) {
				return nil, apperr.New(apperr.CodeInvalidArgument, "--seed 必须为十进制整数。")
			}
			parsed, err := strconv.ParseInt(rawSeed, 10, 64)
			if err != nil {
				return nil, apperr.New(apperr.CodeInvalidArgument, "--seed 数值越界。")
			}
			seedVal = parsed
		}
		return svc.ExecuteSubmit(ctx, app.SubmitCommandOptions{
			ConfigOverride: cfgPath,
			CLIProfile:     prof,
			Action:         inv.commandKey,
			HasModel:       inv.seen["--model"],
			Model:          inv.scalars["--model"],
			HasWorkflow:    inv.seen["--workflow"],
			Workflow:       inv.scalars["--workflow"],
			HasPrompt:      inv.seen["--prompt"],
			Prompt:         inv.scalars["--prompt"],
			HasPromptFile:  inv.seen["--prompt-file"],
			PromptFile:     inv.scalars["--prompt-file"],
			Images:         inv.images,
			HasNegative:    inv.seen["--negative"],
			Negative:       inv.scalars["--negative"],
			HasSeed:        inv.seen["--seed"],
			Seed:           seedVal,
			RequestID:      inv.scalars["--request-id"],
			DryRun:         inv.seen["--dry-run"],
		})

	case "jobs list":
		limit := 20
		if inv.seen["--limit"] {
			rawLim := inv.scalars["--limit"]
			if !decimalIntRe.MatchString(rawLim) {
				return nil, apperr.New(apperr.CodeInvalidArgument, "--limit 必须是 1..100 的十进制整数。")
			}
			v, err := strconv.Atoi(rawLim)
			if err != nil || v < 1 || v > 100 {
				return nil, apperr.New(apperr.CodeInvalidArgument, "--limit 必须在 1..100 范围内。")
			}
			limit = v
		}
		if inv.seen["--request-id"] && inv.scalars["--request-id"] == "" {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--request-id 不能为空。")
		}
		return svc.JobsList(ctx, cfgPath, inv.scalars["--request-id"], limit)

	case "jobs show":
		return svc.JobsShow(ctx, cfgPath, inv.positionals[0])

	case "status":
		return svc.Status(ctx, cfgPath, inv.positionals[0])

	case "wait":
		timeout := 120 * time.Second
		if inv.seen["--timeout"] {
			d, err := parseStrictWaitTimeout(inv.scalars["--timeout"])
			if err != nil {
				return nil, err
			}
			timeout = d
		}
		return svc.Wait(ctx, cfgPath, inv.positionals[0], timeout, inv.seen["--wait-for-output"])

	case "fetch":
		if inv.seen["--output"] && strings.TrimSpace(inv.scalars["--output"]) == "" {
			return nil, apperr.New(apperr.CodeInvalidArgument, "--output 目录路径不能为空。")
		}
		return svc.Fetch(ctx, cfgPath, inv.positionals[0], inv.scalars["--output"])
	}

	return nil, apperr.New(apperr.CodeInvalidArgument, "未知命令。")
}

var asciiProfRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func isValidASCIIProfileArg(s string) bool {
	return asciiProfRe.MatchString(s)
}

func parseStrictWaitTimeout(raw string) (time.Duration, error) {
	if !timeoutSecRe.MatchString(raw) {
		return 0, apperr.New(apperr.CodeInvalidArgument, "--timeout 格式必须为 1..3600 秒的正整数加 s（例如 120s）。")
	}
	secStr := strings.TrimSuffix(raw, "s")
	sec, err := strconv.Atoi(secStr)
	if err != nil || sec < 1 || sec > 3600 {
		return 0, apperr.New(apperr.CodeInvalidArgument, "--timeout 必须在 1s..3600s 范围内。")
	}
	return time.Duration(sec) * time.Second, nil
}

type successEnvelope struct {
	SchemaVersion int      `json:"schema_version"`
	OK            bool     `json:"ok"`
	Data          any      `json:"data"`
	Warnings      []string `json:"warnings"`
}

type errorBody struct {
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	JobID      *string        `json:"job_id"`
	Retryable  bool           `json:"retryable"`
	NextAction string         `json:"next_action"`
	Details    map[string]any `json:"details,omitempty"`
}

type errorEnvelope struct {
	SchemaVersion int       `json:"schema_version"`
	OK            bool      `json:"ok"`
	Error         errorBody `json:"error"`
}

func renderSuccess(res *app.Result, asJSON bool, stdout io.Writer) int {
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if asJSON {
		writeSingleLineJSON(stdout, successEnvelope{
			SchemaVersion: apperr.SchemaVersion,
			OK:            true,
			Data:          res.Data,
			Warnings:      warnings,
		})
		return apperr.ExitOK
	}

	// Clean human-readable fallback without ANSI color codes or TTY prompts.
	raw, _ := json.MarshalIndent(res.Data, "", "  ")
	_, _ = fmt.Fprintln(stdout, string(raw))
	for _, w := range warnings {
		_, _ = fmt.Fprintf(stdout, "WARNING: %s\n", w)
	}
	return apperr.ExitOK
}

func renderError(err error, asJSON bool, stdout, stderr io.Writer) int {
	ae := apperr.As(err)
	if asJSON {
		writeSingleLineJSON(stdout, errorEnvelope{
			SchemaVersion: apperr.SchemaVersion,
			OK:            false,
			Error: errorBody{
				Code:       ae.Code,
				Message:    ae.Message,
				JobID:      ae.JobID,
				Retryable:  ae.Retryable,
				NextAction: ae.NextAction,
				Details:    ae.Details,
			},
		})
		return ae.ExitCode
	}

	if ae.JobID != nil && *ae.JobID != "" {
		_, _ = fmt.Fprintf(stderr, "ERROR [%s] (job_id=%s, next=%s): %s\n", ae.Code, *ae.JobID, ae.NextAction, ae.Message)
	} else {
		_, _ = fmt.Fprintf(stderr, "ERROR [%s] (next=%s): %s\n", ae.Code, ae.NextAction, ae.Message)
	}
	return ae.ExitCode
}

func writeSingleLineJSON(w io.Writer, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	line := bytes.ReplaceAll(buf.Bytes(), []byte("\r"), nil)
	line = bytes.TrimRight(line, "\n")
	line = append(line, '\n')
	_, _ = w.Write(line)
}

func buildHelpTree(out io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:   "starcomfyctl [GLOBAL] COMMAND [SUBCOMMAND] [POSITIONAL] [OPTIONS]",
		Short: "ComfyUI native HTTP & Colab Drive CLI client (Contract 1.0)",
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
		DisableSuggestions: true,
		SilenceErrors:      true,
		SilenceUsage:       true,
	}
	root.SetOut(out)
	root.SetErr(out)
	root.PersistentFlags().String("config", "", "Path to TOML configuration file")
	root.PersistentFlags().String("profile", "", "Target profile name (supported commands only)")
	root.PersistentFlags().Bool("json", false, "Emit single-line UTF-8 JSON protocol output")
	root.PersistentFlags().Bool("no-input", false, "Disable interactive prompts")

	addSubmitFlags := func(c *cobra.Command) {
		c.Flags().String("prompt", "", "Direct UTF-8 prompt text (<= 64 KiB)")
		c.Flags().String("prompt-file", "", "Path to UTF-8 prompt file inside allowed inputs")
		c.Flags().StringArray("image", nil, "Reference/input image path inside allowed inputs (repeatable)")
		c.Flags().String("negative", "", "Explicit negative prompt override")
		c.Flags().Int64("seed", -1, "Seed integer (0..9007199254740991, or -1 for auto)")
		c.Flags().String("request-id", "", "Caller-assigned idempotency request ID")
		c.Flags().Bool("dry-run", false, "Validate and resolve plan without side effects")
	}

	root.AddCommand(
		&cobra.Command{Use: "version", Short: "Show binary and CLI contract version"},
		&cobra.Command{Use: "init", Short: "Idempotently initialize local config and workspace directories"},
		&cobra.Command{Use: "doctor", Short: "Run read-only environment and backend health checks"},
	)

	profCmd := &cobra.Command{Use: "profile", Short: "Inspect or switch configured profiles"}
	profCmd.AddCommand(
		&cobra.Command{Use: "list", Short: "List configured profiles and effective current default"},
		&cobra.Command{Use: "show", Short: "Show selected profile without credentials"},
		&cobra.Command{Use: "use NAME", Short: "Atomically update defaults.profile in config.toml"},
	)
	root.AddCommand(profCmd)

	wfCmd := &cobra.Command{Use: "workflow", Short: "List, inspect, and validate workflows"}
	wfCmd.AddCommand(
		&cobra.Command{Use: "list", Short: "List built-in and visible custom workflows"},
		&cobra.Command{Use: "inspect NAME", Short: "Inspect workflow capabilities and required model files"},
		&cobra.Command{Use: "validate [NAME]", Short: "Validate local workflow graphs or check remote /object_info"},
	)
	root.AddCommand(wfCmd)

	genCmd := &cobra.Command{Use: "generate", Short: "Generate art, style-referenced images, or FLUX images"}
	genCmd.Flags().String("model", "", "Model family (krea2 or flux)")
	addSubmitFlags(genCmd)

	editCmd := &cobra.Command{Use: "edit", Short: "Edit a single image with Qwen"}
	editCmd.Flags().String("model", "", "Model family (qwen)")
	addSubmitFlags(editCmd)

	vidCmd := &cobra.Command{Use: "video", Short: "Generate text-to-video or image-to-video with Wan 2.2"}
	vidCmd.Flags().String("model", "", "Model family (wan22)")
	addSubmitFlags(vidCmd)

	subCmd := &cobra.Command{Use: "submit", Short: "Submit an explicit built-in or trusted custom workflow"}
	subCmd.Flags().String("workflow", "", "Explicit workflow name (without .json)")
	addSubmitFlags(subCmd)

	root.AddCommand(genCmd, editCmd, vidCmd, subCmd)

	jobsCmd := &cobra.Command{Use: "jobs", Short: "Query local SQLite job history"}
	jobsListCmd := &cobra.Command{Use: "list", Short: "List local job records"}
	jobsListCmd.Flags().String("request-id", "", "Exact request_id lookup")
	jobsListCmd.Flags().Int("limit", 20, "Maximum items to return (1..100)")
	jobsShowCmd := &cobra.Command{Use: "show ID", Short: "Show local job snapshot without network calls"}
	jobsCmd.AddCommand(jobsListCmd, jobsShowCmd)
	root.AddCommand(jobsCmd)

	statusCmd := &cobra.Command{Use: "status ID", Short: "Check job status once against its original backend"}
	waitCmd := &cobra.Command{Use: "wait ID", Short: "Poll job status with bounded timeout"}
	waitCmd.Flags().String("timeout", "120s", "Bounded wait duration in seconds (1s..3600s)")
	waitCmd.Flags().Bool("wait-for-output", false, "Wait for Drive output synchronization (Drive only)")
	fetchCmd := &cobra.Command{Use: "fetch ID", Short: "Verify status and fetch formal media outputs atomically"}
	fetchCmd.Flags().String("output", "", "Target directory inside configured outputs root")

	root.AddCommand(statusCmd, waitCmd, fetchCmd)
	return root
}

func findHelpTarget(root *cobra.Command, path []string) *cobra.Command {
	cur := root
	for _, seg := range path {
		var matched *cobra.Command
		for _, sub := range cur.Commands() {
			fields := strings.Fields(sub.Use)
			if len(fields) > 0 && fields[0] == seg {
				matched = sub
				break
			}
		}
		if matched == nil {
			return root
		}
		cur = matched
	}
	return cur
}
