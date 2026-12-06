package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"audesk/server/deploy"
)

type RunnerConfig struct {
	DataDir          string
	DeployEnvPath    string
	ServerBinaryPath string
	Release          *ReleaseClient
	ExecCommand      func(ctx context.Context, name string, args ...string) *exec.Cmd
	FallbackScript   []byte
}

func RunPending(ctx context.Context, cfg RunnerConfig) error {
	if cfg.DataDir == "" {
		return errors.New("data dir is required")
	}
	if cfg.DeployEnvPath == "" {
		cfg.DeployEnvPath = DefaultDeployEnvPath
	}
	if cfg.ServerBinaryPath == "" {
		cfg.ServerBinaryPath = DefaultServerBinaryPath
	}
	if cfg.Release == nil {
		cfg.Release = NewReleaseClient()
	}
	if cfg.ExecCommand == nil {
		cfg.ExecCommand = exec.CommandContext
	}
	if len(cfg.FallbackScript) == 0 {
		cfg.FallbackScript = deploy.Script
	}

	opsDir := filepath.Join(cfg.DataDir, "ops")
	stateDir := filepath.Join(cfg.DataDir, "ops-state")
	if err := os.MkdirAll(stateDir, 0750); err != nil {
		return fmt.Errorf("create ops-state dir: %w", err)
	}
	matchGroupReadable(cfg.DataDir, stateDir)

	lockPath := filepath.Join(stateDir, "run.lock")
	lockFile, err := acquireOpsLock(lockPath)
	if err != nil {
		return fmt.Errorf("ops runner lock busy: %w", err)
	}
	matchGroupReadable(cfg.DataDir, lockPath)
	defer releaseOpsLock(lockFile)

	reqPath := filepath.Join(opsDir, "request.json")
	statusPath := filepath.Join(stateDir, "status.json")
	logPath := filepath.Join(stateDir, "ops.log")

	rawReq, err := os.ReadFile(reqPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read ops request: %w", err)
	}
	// Remove request file immediately so systemd PathExists does not retrigger in a loop.
	_ = os.Remove(reqPath)

	var req OpsRequest
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return fmt.Errorf("parse ops request: %w", err)
	}

	startedAt := time.Now().Unix()
	status := OpsStatus{
		Available: true,
		ID:        req.ID,
		Action:    req.Action,
		State:     "running",
		TargetTag: req.TargetTag,
		Mirror:    req.Mirror,
		StartedAt: startedAt,
		Message:   "正在执行 VPS 运维任务…",
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0640)
	if err != nil {
		return fmt.Errorf("open ops log: %w", err)
	}
	matchGroupReadable(cfg.DataDir, logPath)
	writeLog := func(format string, args ...any) {
		line := fmt.Sprintf("[%s] %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
		_, _ = logFile.WriteString(line)
		_ = logFile.Sync()
	}
	saveStatus := func() {
		status.LogTail = readTail(logPath, maxLogTailBytes)
		_ = writeJSONAtomic(statusPath, status, 0640)
		matchGroupReadable(cfg.DataDir, statusPath)
	}

	writeLog("Starting ops task id=%s action=%s", req.ID, req.Action)
	saveStatus()

	runErr := executeTask(ctx, cfg, req, logFile, writeLog, func(msg, resolvedTag string) {
		status.Message = msg
		if resolvedTag != "" {
			status.TargetTag = resolvedTag
		}
		saveStatus()
	})

	_ = logFile.Sync()
	_ = logFile.Close()
	matchGroupReadable(cfg.DataDir, logPath)

	status.FinishedAt = time.Now().Unix()
	if runErr != nil {
		status.State = "failed"
		status.Error = runErr.Error()
		status.Message = "任务执行失败（若已触及系统文件，部署脚本已尝试自动回滚）"
	} else {
		status.State = "succeeded"
		status.Error = ""
		if req.Action == "upgrade" {
			status.Message = fmt.Sprintf("VPS 已成功升级至 %s", status.TargetTag)
		} else {
			status.Message = "VPS 部署配置已成功应用"
		}
	}
	saveStatus()
	return runErr
}

func executeTask(
	ctx context.Context,
	cfg RunnerConfig,
	req OpsRequest,
	logWriter io.Writer,
	writeLog func(string, ...any),
	updateProgress func(msg, resolvedTag string),
) error {
	deployCfg, err := ReadDeployEnv(cfg.DeployEnvPath)
	if err != nil {
		return fmt.Errorf("读取 %s 失败: %w", cfg.DeployEnvPath, err)
	}

	tmpDir, err := os.MkdirTemp("", "audesk-ops-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	var serverBin, serverSHA string
	var scriptBytes []byte

	switch req.Action {
	case "upgrade":
		mirror := req.Mirror
		if mirror == "" {
			mirror = deployCfg.Mirror
		}
		deployCfg.Mirror = normalizeMirror(mirror)
		updateProgress(fmt.Sprintf("正在解析目标版本 %s…", req.TargetTag), "")
		writeLog("Resolving release target=%s mirror=%s", req.TargetTag, deployCfg.Mirror)

		resolved, err := cfg.Release.ResolveRelease(ctx, req.TargetTag, deployCfg.Mirror, deployCfg.ReleaseRepo, deployCfg.CNBRepo)
		if err != nil {
			return err
		}
		writeLog("Resolved release %s (source=%s sha256=%s)", resolved.Tag, resolved.Source, resolved.SHA256)
		updateProgress(fmt.Sprintf("正在下载并校验 %s…", resolved.Tag), resolved.Tag)

		serverBin = filepath.Join(tmpDir, serverAssetName)
		dlSource, err := cfg.Release.DownloadVerifiedServer(ctx, resolved, serverBin)
		if err != nil {
			return err
		}
		serverSHA = resolved.SHA256
		writeLog("Downloaded and verified %s from %s", serverAssetName, dlSource)

		// Extract the target release's embedded deploy-vps.sh so the entire VPS stack upgrades together.
		// Refuse targets that lack -print-deploy-script to avoid downgrading away the Web panel & ops runner.
		extractCmd := cfg.ExecCommand(ctx, serverBin, "-print-deploy-script")
		var extracted bytes.Buffer
		extractCmd.Stdout = &extracted
		if err := extractCmd.Run(); err != nil || !bytes.HasPrefix(extracted.Bytes(), []byte("#!/usr/bin/env bash")) {
			writeLog("Target binary %s does not export embedded deploy-vps.sh (%v); aborting upgrade", resolved.Tag, err)
			return fmt.Errorf("目标版本 %s 不包含内嵌部署脚本（不支持 Web 面板整机升级），已中止以免丢失管理面板", resolved.Tag)
		}
		scriptBytes = extracted.Bytes()
		writeLog("Extracted embedded deploy-vps.sh from %s (%d bytes)", resolved.Tag, len(scriptBytes))
		updateProgress(fmt.Sprintf("正在执行整机升级至 %s…", resolved.Tag), resolved.Tag)

	case "apply_config":
		if req.DeployConfig == nil {
			return errors.New("missing deploy_config payload")
		}
		merged, err := MergeEditableDeployConfig(deployCfg, *req.DeployConfig)
		if err != nil {
			return err
		}
		deployCfg = merged
		serverBin = cfg.ServerBinaryPath
		serverSHA, err = sha256File(serverBin)
		if err != nil {
			return fmt.Errorf("校验当前服务端程序失败: %w", err)
		}
		scriptBytes = cfg.FallbackScript
		writeLog("Applying updated VPS deployment config (https=%s public_url=%s http_port=%d mirror=%s)",
			deployCfg.HTTPSMode, deployCfg.PublicURL, deployCfg.HTTPPort, deployCfg.Mirror)
		updateProgress("正在应用 VPS 部署配置…", "")

	default:
		return fmt.Errorf("unsupported ops action %q", req.Action)
	}

	if len(scriptBytes) == 0 {
		return errors.New("embedded deploy-vps.sh is empty")
	}
	scriptPath := filepath.Join(tmpDir, "deploy-vps.sh")
	if err := os.WriteFile(scriptPath, scriptBytes, 0700); err != nil {
		return err
	}

	args := append([]string{scriptPath}, BuildDeployArgs(deployCfg, serverBin, serverSHA)...)
	writeLog("Running bash deploy-vps.sh %s", strings.Join(args[1:], " "))

	cmd := cfg.ExecCommand(ctx, "bash", args...)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	if err := cmd.Run(); err != nil {
		writeLog("deploy-vps.sh exited with error: %v", err)
		return fmt.Errorf("部署脚本执行失败: %w", err)
	}
	writeLog("deploy-vps.sh completed successfully")
	return nil
}

func sha256File(path string) (string, error) {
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
