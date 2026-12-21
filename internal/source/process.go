package source

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"yingshi/internal/jsonutil"
	"yingshi/internal/sysproc"
)

type scriptProcess struct {
	name       string
	closing    chan struct{}
	closeOnce  sync.Once
	proc       *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	responses  chan []byte
	dead       chan struct{}
	gate       chan struct{}
	foreground atomic.Bool
	script     string
}

// Alive reports whether the interpreter process is still running.
func (instance *scriptProcess) Alive() bool {
	select {
	case <-instance.dead:
		return false
	default:
		return true
	}
}

// Both script hosts serialize calls over one private JSON-lines pipe.
func startScript(ctx context.Context, command *exec.Cmd, name, script string) (Plugin, error) {
	command.Stderr = io.Discard
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	if err := sysproc.Start(command); err != nil {
		return nil, err
	}
	instance := &scriptProcess{name: name, closing: make(chan struct{}), proc: command, stdin: stdin, stdout: stdout,
		responses: make(chan []byte, 1), dead: make(chan struct{}), gate: make(chan struct{}, 1), script: script}
	go func() {
		readLines(stdout, instance.responses, instance.closing)
		close(instance.dead)
	}()
	return instance, nil
}

// Never pin the capacity of the largest previous reply in an idle runtime.
func readLines(reader io.Reader, lines chan<- []byte, closing <-chan struct{}) {
	defer close(lines)
	r := bufio.NewReaderSize(reader, 32*1024)
	const maxReply = 64 * 1024 * 1024
	for {
		var line []byte
		for {
			part, err := r.ReadSlice('\n')
			if len(line)+len(part) > maxReply {
				return
			}
			line = append(line, part...)
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil && (err != io.EOF || len(line) == 0) {
				return
			}
			break
		}
		select {
		case lines <- line:
		case <-closing:
			return
		}
	}
}

func (instance *scriptProcess) Call(action string, params map[string]any) (any, error) {
	return instance.CallContext(context.Background(), action, params)
}

// Cancel queued calls without killing an unrelated in-flight call.
func (instance *scriptProcess) CallContext(ctx context.Context, action string, params map[string]any) (any, error) {
	select {
	case instance.gate <- struct{}{}:
		defer func() { <-instance.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cancel := ctx.Done()
	request, err := jsonutil.Marshal(map[string]any{"action": action, "params": params})
	if err != nil {
		return nil, err
	}
	if _, err := instance.stdin.Write(append(request, '\n')); err != nil {
		return nil, &RuntimeDeadError{Err: errors.New(instance.name + " 站源进程已退出")}
	}
	timer := time.NewTimer(65 * time.Second)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-instance.responses:
			if !ok {
				return nil, &RuntimeDeadError{Err: errors.New(instance.name + " 运行失败；请检查站源脚本和依赖")}
			}
			reply, err := jsonutil.DecodeObject(line)
			if err != nil {
				// Stray source output must not break the protocol.
				fmt.Fprintln(os.Stderr, instance.name+" 站源输出：", string(line))
				continue
			}
			if message, ok := reply["error"].(string); ok && message != "" {
				return nil, errors.New(message)
			}
			data := reply["result"]
			if action == "proxy" {
				if items, ok := data.([]any); ok && len(items) >= 3 {
					if encoded, ok := items[2].(map[string]any); ok {
						if value, ok := encoded["base64"].(string); ok {
							raw, err := base64.StdEncoding.DecodeString(value)
							if err != nil {
								return nil, errors.New("站源代理返回了无效的视频数据")
							}
							items[2] = raw
						}
					}
				}
			}
			return data, nil
		case <-timer.C:
			if instance.proc.Process != nil {
				_ = instance.proc.Process.Kill()
			}
			return nil, &RuntimeDeadError{Err: errors.New(instance.name + " 站源执行超时")}
		case <-cancel:
			// A foreground Spider may run a local video proxy in another
			// thread. Drain this one reply rather than killing playback.
			if action == "search" && instance.foreground.Load() {
				cancel = nil
				continue
			}
			if instance.proc.Process != nil {
				_ = instance.proc.Process.Kill()
			}
			return nil, &RuntimeDeadError{Err: ctx.Err()}
		}
	}
}

func (instance *scriptProcess) Close() {
	instance.closeOnce.Do(instance.shutdown)
}

func (instance *scriptProcess) shutdown() {
	close(instance.closing)

	if instance.proc.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = instance.proc.Wait()
			close(done)
		}()
		if instance.name == "JS" || instance.proc.Process.Signal(os.Interrupt) != nil {
			// Windows cannot deliver Interrupt; terminate right away
			// instead of waiting for the grace period.
			_ = instance.proc.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = instance.proc.Process.Kill()
			<-done
		}
	}
	_ = instance.stdin.Close()
	_ = instance.stdout.Close()
}

// marshalExt is shared with the JavaScript host.
func marshalExt(source map[string]any) string {
	value, ok := source["ext"]
	if !ok || value == nil {
		return "{}"
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}
