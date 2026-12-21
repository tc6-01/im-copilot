package cliexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type RunSpec struct {
	Bin     string
	Args    []string
	Stdin   []byte
	Env     []string
	WorkDir string
	Timeout time.Duration
}

type RunResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	TimedOut bool
}

type Runner struct{}

func New() *Runner { return &Runner{} }

func (r *Runner) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, spec.Bin, spec.Args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	cmd.Env = append(cmd.Env, spec.Env...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// Ensure child process group is terminated cleanly on cancel.
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second

	err := cmd.Run()
	res := RunResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		TimedOut: errors.Is(runCtx.Err(), context.DeadlineExceeded),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, fmt.Errorf("%s %v failed (exit=%d, timedOut=%v): %w | stderr=%s",
			spec.Bin, spec.Args, res.ExitCode, res.TimedOut, err, strings.TrimSpace(string(res.Stderr)))
	}
	return res, nil
}

type StreamHandle struct {
	Lines <-chan []byte
	Ready <-chan struct{}
	Err   <-chan error
	Stop  func() error
}

// StartStream starts a long-running NDJSON CLI subprocess in its own process group.
// Calling Stop sends SIGTERM first and waits up to 5s (so `dws event` cleanly unsubscribes).
func (r *Runner) StartStream(ctx context.Context, spec RunSpec, readyMarker string) (*StreamHandle, error) {
	cmd := exec.Command(spec.Bin, spec.Args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	cmd.Env = append(cmd.Env, spec.Env...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	linesCh := make(chan []byte, 64)
	readyCh := make(chan struct{})
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})

	var readyOnce sync.Once
	markReady := func() { readyOnce.Do(func() { close(readyCh) }) }
	if readyMarker == "" {
		markReady()
	}

	var stopOnce sync.Once
	stopFn := func() error {
		stopOnce.Do(func() {
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			select {
			case <-doneCh:
			case <-time.After(5 * time.Second):
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}
		})
		return nil
	}

	go func() {
		<-ctx.Done()
		_ = stopFn()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// Read stderr for ready marker.
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stderrPipe)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			if readyMarker != "" && strings.Contains(sc.Text(), readyMarker) {
				markReady()
			}
		}
	}()

	// Read stdout NDJSON lines.
	go func() {
		defer wg.Done()
		defer close(linesCh)
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			b := bytes.TrimSpace(sc.Bytes())
			if len(b) == 0 {
				continue
			}
			cp := make([]byte, len(b))
			copy(cp, b)
			select {
			case linesCh <- cp:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		err := cmd.Wait()
		close(doneCh)
		markReady()
		errCh <- err
		close(errCh)
	}()

	return &StreamHandle{
		Lines: linesCh,
		Ready: readyCh,
		Err:   errCh,
		Stop:  stopFn,
	}, nil
}
