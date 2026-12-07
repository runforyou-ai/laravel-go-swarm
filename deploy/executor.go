package deploy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/joho/godotenv"
)

// CmdSpec 描述一次外部命令执行请求。
type CmdSpec struct {
	Name   string
	Args   []string
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// CmdResult 保存命令执行的完整标准输出与标准错误。
type CmdResult struct {
	Stdout string
	Stderr string
}

// Executor 抽象本机与远端 CLI 命令执行，便于单元测试替换。
type Executor interface {
	Run(ctx context.Context, spec CmdSpec) (CmdResult, error)
}

// OSExecutor 使用 os/exec 在真实操作系统中执行命令。
type OSExecutor struct{}

// Run 执行 CmdSpec 指定的外部命令并返回输出结果；失败时附带 stderr 摘要。
func (OSExecutor) Run(ctx context.Context, spec CmdSpec) (CmdResult, error) {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	if len(spec.Env) > 0 {
		cmd.Env = append(os.Environ(), spec.Env...)
	}
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	if spec.Stdout != nil {
		cmd.Stdout = io.MultiWriter(&stdoutBuf, spec.Stdout)
	} else {
		cmd.Stdout = &stdoutBuf
	}
	if spec.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&stderrBuf, spec.Stderr)
	} else {
		cmd.Stderr = &stderrBuf
	}

	err := cmd.Run()
	res := CmdResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}
	if err != nil {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		if detail != "" {
			return res, fmt.Errorf("%s %s: %w (%s)", spec.Name, strings.Join(spec.Args, " "), err, detail)
		}
		return res, fmt.Errorf("%s %s: %w", spec.Name, strings.Join(spec.Args, " "), err)
	}
	return res, nil
}

// normalizeEnvFile 解析本地 .env 并生成无引号的 0600 临时文件，供 docker --env-file 直接传递。
func normalizeEnvFile(srcPath string) (string, func(), error) {
	parsed, err := godotenv.Read(srcPath)
	if err != nil {
		return "", func() {}, fmt.Errorf("read env_file %s: %w", srcPath, err)
	}

	var buf strings.Builder
	for _, k := range slices.Sorted(maps.Keys(parsed)) {
		if strings.ContainsAny(k, "=\r\n") {
			return "", func() {}, fmt.Errorf("env_file %s: invalid variable name %q", srcPath, k)
		}
		v := parsed[k]
		if strings.ContainsAny(v, "\r\n") {
			return "", func() {}, fmt.Errorf("env_file %s: variable %s contains unsupported newline for docker --env-file", srcPath, k)
		}
		buf.WriteString(k)
		buf.WriteByte('=')
		buf.WriteString(v)
		buf.WriteByte('\n')
	}

	tmp, err := os.CreateTemp("", "swarm-env-*")
	if err != nil {
		return "", func() {}, fmt.Errorf("create temp env file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("chmod temp env file: %w", err)
	}
	if _, err := io.WriteString(tmp, buf.String()); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write temp env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close temp env file: %w", err)
	}
	return tmpPath, cleanup, nil
}
