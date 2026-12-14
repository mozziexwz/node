package agentupdater

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLimitedWriterConcurrentBounds(t *testing.T) {
	const limit = 64 << 10
	var out bytes.Buffer
	lw := &limitedWriter{w: &out, n: limit}

	const workers = 16
	const writesPerWorker = 200
	chunk := bytes.Repeat([]byte("A"), 256)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < writesPerWorker; j++ {
				n, err := lw.Write(chunk)
				if err != nil || n != len(chunk) {
					t.Errorf("unexpected Write(%d, %v)", n, err)
					return
				}
				_ = lw.String()
			}
		}()
	}
	wg.Wait()

	if len(lw.String()) != limit {
		t.Fatalf("buffer length = %d, want exact cap %d", len(lw.String()), limit)
	}
}

func TestAgentUpdaterOutputHelper(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	mode := os.Getenv("UPDATER_HELPER_MODE")
	emitBoth := func(stdoutPayload, stderrPayload []byte) {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if len(stdoutPayload) > 0 {
				_, _ = os.Stdout.Write(stdoutPayload)
			}
		}()
		go func() {
			defer wg.Done()
			if len(stderrPayload) > 0 {
				_, _ = os.Stderr.Write(stderrPayload)
			}
		}()
		wg.Wait()
	}

	switch mode {
	case "empty":
		os.Exit(0)
	case "exact64k":
		// Split 64 KiB across both streams while keeping a known 错误： line inside the cap.
		msg := []byte("错误：恰好达到限制\n")
		outPad := bytes.Repeat([]byte("o"), (32<<10)-len(msg))
		errPad := bytes.Repeat([]byte("e"), 32<<10)
		emitBoth(append(outPad, msg...), errPad)
		os.Exit(1)
	case "over128k":
		// Concurrent stdout + stderr > 128 KiB total (without an error marker inside first 64 KiB).
		emitBoth(bytes.Repeat([]byte("1"), 80<<10), bytes.Repeat([]byte("2"), 80<<10))
		os.Exit(1)
	case "fail_sanitized":
		longDetail := "错误：安装失败\t详情\x01" + strings.Repeat("x", 260) + "\n"
		emitBoth([]byte("normal stdout line\n"), []byte(longDetail))
		os.Exit(1)
	case "rollback_restore":
		emitBoth([]byte("尝试启动失败\n已尝试恢复原文件与服务\n"), []byte("错误：新服务未就绪\n"))
		os.Exit(1)
	case "rollback_alt":
		emitBoth([]byte("stderr note\n"), []byte("已尝试回滚\n错误：安装中止\n"))
		os.Exit(1)
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(2)
	}
}

func TestRunInstallerCommandSubprocessOutputs(t *testing.T) {
	runCase := func(t *testing.T, mode string) (bool, error, *exec.Cmd) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentUpdaterOutputHelper$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "UPDATER_HELPER_MODE="+mode)
		rolledBack, err := runInstallerCommand(cmd)
		return rolledBack, err, cmd
	}

	t.Run("empty_success", func(t *testing.T) {
		rolledBack, err, cmd := runCase(t, "empty")
		if err != nil || rolledBack {
			t.Fatalf("expected nil err & no rollback, got rolledBack=%v err=%v", rolledBack, err)
		}
		if cmd.Stdout != cmd.Stderr {
			t.Fatal("expected cmd.Stdout and cmd.Stderr to share the same writer pointer")
		}
	})

	t.Run("exact_64k_boundary", func(t *testing.T) {
		rolledBack, err, _ := runCase(t, "exact64k")
		if err == nil || rolledBack {
			t.Fatalf("expected non-rollback failure, got rolledBack=%v err=%v", rolledBack, err)
		}
		if err.Error() != "恰好达到限制" && err.Error() != "安装脚本执行失败，请查看本机服务日志" {
			t.Fatalf("unexpected error at 64k boundary: %v", err)
		}
	})

	t.Run("over_128k_capped", func(t *testing.T) {
		rolledBack, err, _ := runCase(t, "over128k")
		if err == nil || rolledBack {
			t.Fatalf("expected failure without rollback, got rolledBack=%v err=%v", rolledBack, err)
		}
		if err.Error() != "安装脚本执行失败，请查看本机服务日志" {
			t.Fatalf("expected default safe error when capped before error marker, got %v", err)
		}
	})

	t.Run("fail_sanitized", func(t *testing.T) {
		rolledBack, err, _ := runCase(t, "fail_sanitized")
		if err == nil || rolledBack {
			t.Fatalf("expected sanitized error without rollback, got rolledBack=%v err=%v", rolledBack, err)
		}
		msg := err.Error()
		if strings.ContainsAny(msg, "\r\n\t\x01") {
			t.Fatalf("control chars were not sanitized: %q", msg)
		}
		if len([]rune(msg)) != 240 {
			t.Fatalf("expected sanitized rune cap 240, got %d (%q)", len([]rune(msg)), msg)
		}
	})

	t.Run("rollback_restore", func(t *testing.T) {
		rolledBack, err, _ := runCase(t, "rollback_restore")
		if !rolledBack || err == nil || err.Error() != "新服务未就绪" {
			t.Fatalf("got rolledBack=%v err=%v", rolledBack, err)
		}
	})

	t.Run("rollback_alt", func(t *testing.T) {
		rolledBack, err, _ := runCase(t, "rollback_alt")
		if !rolledBack || err == nil || err.Error() != "安装中止" {
			t.Fatalf("got rolledBack=%v err=%v", rolledBack, err)
		}
	})
}
