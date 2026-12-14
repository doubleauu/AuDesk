package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Only allowlisted descriptions may reach the status file or journal.
// Preserve the underlying error for errors.Is without printing it.
type taskFailure struct {
	message string
	cause   error
}

func (e *taskFailure) Error() string { return e.message }
func (e *taskFailure) Unwrap() error { return e.cause }
func failure(message string, cause error) error {
	if errors.Is(cause, context.DeadlineExceeded) {
		message += "（请求超时）"
	}
	return &taskFailure{message, cause}
}
func FailureSummary(err error) string {
	var e *taskFailure
	if errors.As(err, &e) {
		return e.message
	}
	return "无法初始化运维任务，请检查任务锁、请求文件和数据目录权限"
}

// Consume stderr without persisting its contents. The deployment script also
// runs independently, so recognize its existing rollback messages.
type deployReport struct {
	line            []byte
	overflow        bool
	phase, rollback string
}

func (d *deployReport) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, done := bytes.Cut(p, []byte{'\n'})
		if len(d.line)+len(part) > 2048 {
			d.overflow = true
		}
		if !d.overflow {
			d.line = append(d.line, part...)
		}
		if !done {
			break
		}
		if !d.overflow {
			d.observe(strings.TrimSpace(string(d.line)))
		}
		d.line = d.line[:0]
		d.overflow = false
		p = rest
	}
	return n, nil
}

var deployPhases = map[string]string{
	"writing managed deployment files":                     "写入服务配置",
	"reloading systemd units":                              "重载 systemd",
	"applying AuDesk firewall and starting WireGuard/GOST": "应用网络配置",
	"restarting AuDesk GOST/server":                        "重启转发与控制面",
	"waiting for the control plane health check":           "控制面健康检查",
	"applying Caddy configuration":                         "应用 Caddy 配置",
	"enabling AuDesk services":                             "启用服务",
}

func (d *deployReport) observe(line string) {
	switch {
	case strings.HasPrefix(line, "AuDesk deployment failed while "):
		name := strings.TrimSuffix(strings.TrimPrefix(line, "AuDesk deployment failed while "), ". Restoring the previous installation.")
		d.phase = deployPhases[name]
	case line == "Control-plane port validation failed.":
		d.phase = "控制面端口预检"
	case line == "Network configuration validation failed.":
		d.phase = "网络配置校验"
	case line == "AuDesk rollback completed." && d.rollback == "":
		d.rollback = "已完成回滚"
	case strings.HasPrefix(line, "AuDesk rollback was incomplete."):
		d.rollback = "回滚未完成，请立即核查受保护备份与服务状态"
	}
}
func (d *deployReport) failure(err error) error {
	if len(d.line) > 0 && !d.overflow {
		d.observe(strings.TrimSpace(string(d.line)))
	}
	if d.phase == "" {
		d.phase = "部署脚本"
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		d.phase += fmt.Sprintf("（退出码 %d）", exit.ExitCode())
	}
	if d.rollback == "" {
		d.rollback = "未收到回滚结果，请核查服务状态"
	}
	return failure(d.phase+"失败，"+d.rollback, err)
}
