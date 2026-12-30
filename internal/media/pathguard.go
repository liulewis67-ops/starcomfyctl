package media

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"starcomfyctl/internal/apperr"
)

var windowsReservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {}, "COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {}, "LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

// EvalRealPath resolves symlinks, Windows junctions, and 8.3 short names on the deepest
// existing ancestor of p, then appends any not-yet-created child segments.
func EvalRealPath(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", apperr.New(apperr.CodeInvalidArgument, "路径不能为空或包含空字符。")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", apperr.New(apperr.CodePathDenied, "无法解析路径。").WithCause(err)
	}
	abs = filepath.Clean(abs)

	var tail []string
	cur := abs
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return "", apperr.New(apperr.CodePathDenied, "无法解析真实路径或符号链接。").WithCause(evalErr)
			}
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out), nil
		}
		if !os.IsNotExist(err) {
			return "", apperr.New(apperr.CodePathDenied, "无法访问路径父目录。").WithCause(err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached filesystem root without finding an existing directory (e.g. unmounted drive).
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// IsWithinDir reports whether targetReal is equal to or nested inside rootReal,
// respecting volume/UNC boundaries and OS case sensitivity.
func IsWithinDir(rootReal, targetReal string) bool {
	rootClean := filepath.Clean(rootReal)
	targetClean := filepath.Clean(targetReal)

	rootVol := filepath.VolumeName(rootClean)
	targetVol := filepath.VolumeName(targetClean)
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(rootVol, targetVol) {
			return false
		}
		rootNorm := strings.ToLower(rootClean)
		targetNorm := strings.ToLower(targetClean)
		rel, err := filepath.Rel(rootNorm, targetNorm)
		if err != nil {
			return false
		}
		if rel == "." {
			return true
		}
		return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}

	if rootVol != targetVol {
		return false
	}
	rel, err := filepath.Rel(rootClean, targetClean)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// RejectRemoteOrURL rejects URLs and remote: prefixes in local file arguments.
func RejectRemoteOrURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(raw, 0) {
		return apperr.New(apperr.CodeInvalidArgument, "文件路径不能为空。")
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"http://", "https://", "file://", "ftp://", "remote:"} {
		if strings.HasPrefix(lower, prefix) {
			return apperr.New(apperr.CodeInvalidArgument, "仅允许本地普通文件路径，拒绝网址或 remote: 引用。")
		}
	}
	return nil
}

// ResolveWorkspacePath resolves relOrAbs against workspace (never against current shell cwd).
func ResolveWorkspacePath(workspace, relOrAbs string) (string, error) {
	if relOrAbs == "" || strings.ContainsRune(relOrAbs, 0) {
		return "", apperr.New(apperr.CodeInvalidArgument, "路径不能为空。")
	}
	// On Windows, a rooted path without drive letter like "\foo" or "/foo" is NOT truly absolute
	// unless it has a volume/UNC prefix; filepath.IsAbs checks both drive/UNC and root slash.
	if filepath.IsAbs(relOrAbs) {
		return filepath.Clean(relOrAbs), nil
	}
	if runtime.GOOS == "windows" && (strings.HasPrefix(relOrAbs, `\`) || strings.HasPrefix(relOrAbs, `/`)) {
		return "", apperr.New(apperr.CodePathDenied, "Windows 路径缺少盘符或越出工作区边界。")
	}
	return filepath.Clean(filepath.Join(workspace, relOrAbs)), nil
}

// ResolveInputFile resolves an input file (--image or --prompt-file) relative to workspace,
// enforces that its real path falls within at least one allowed input root, and verifies it is a regular file.
func ResolveInputFile(workspace string, inputRoots []string, rawPath string, missingCode string) (string, os.FileInfo, error) {
	if err := RejectRemoteOrURL(rawPath); err != nil {
		return "", nil, err
	}
	candidate, err := ResolveWorkspacePath(workspace, rawPath)
	if err != nil {
		return "", nil, err
	}
	realCandidate, err := EvalRealPath(candidate)
	if err != nil {
		return "", nil, err
	}

	allowed := false
	for _, root := range inputRoots {
		realRoot, rootErr := EvalRealPath(root)
		if rootErr != nil {
			continue
		}
		if IsWithinDir(realRoot, realCandidate) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", nil, apperr.New(apperr.CodePathDenied, "输入文件越出受信任的 inputs 目录边界。")
	}

	info, statErr := os.Stat(realCandidate)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return "", nil, apperr.New(missingCode, "指定的输入文件不存在。").WithCause(statErr)
		}
		return "", nil, apperr.New(apperr.CodePathDenied, "无法读取输入文件。").WithCause(statErr)
	}
	if !info.Mode().IsRegular() {
		return "", nil, apperr.New(missingCode, "输入路径必须是普通文件。")
	}
	return realCandidate, info, nil
}

// ResolveOutputDir resolves the destination directory for `fetch` and verifies it stays within outputsRoot.
func ResolveOutputDir(workspace, outputsRoot, customOutput, jobID string) (string, error) {
	realOutputsRoot, err := EvalRealPath(outputsRoot)
	if err != nil {
		return "", err
	}
	var candidate string
	if customOutput == "" {
		candidate = filepath.Join(realOutputsRoot, jobID)
	} else {
		if strings.ContainsRune(customOutput, 0) {
			return "", apperr.New(apperr.CodeInvalidArgument, "输出路径包含非法字符。")
		}
		candidate, err = ResolveWorkspacePath(workspace, customOutput)
		if err != nil {
			return "", err
		}
	}
	realCandidate, err := EvalRealPath(candidate)
	if err != nil {
		return "", err
	}
	if !IsWithinDir(realOutputsRoot, realCandidate) {
		return "", apperr.New(apperr.CodePathDenied, "输出目录必须位于配置的 outputs 根目录内。")
	}
	return realCandidate, nil
}

// ValidateSafeFilename ensures a remote or Drive filename is a plain base filename
// with no path traversal, drive specifier, control characters, or Windows device name.
func ValidateSafeFilename(name string) (string, error) {
	if name == "" || name == "." || name == ".." {
		return "", apperr.New(apperr.CodeIntegrityError, "远端文件名无效。")
	}
	if strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..") {
		// Wait: "a..b.png" could exist legitimately? Check path segments instead, only forbid ".." as name or slashes/colons.
	}
	if strings.ContainsAny(name, `/\:`) {
		return "", apperr.New(apperr.CodeIntegrityError, "远端文件名包含非法路径分隔符。")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", apperr.New(apperr.CodeIntegrityError, "远端文件名包含控制字符。")
		}
	}
	trimmedRight := strings.TrimRight(name, ". ")
	if trimmedRight == "" || trimmedRight != name {
		return "", apperr.New(apperr.CodeIntegrityError, "远端文件名尾部非法。")
	}
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	if _, reserved := windowsReservedNames[strings.ToUpper(stem)]; reserved {
		return "", apperr.New(apperr.CodeIntegrityError, fmt.Sprintf("远端文件名使用了保留设备名: %s", stem))
	}
	if filepath.Base(name) != name {
		return "", apperr.New(apperr.CodeIntegrityError, "远端文件名越出单文件名边界。")
	}
	return name, nil
}
