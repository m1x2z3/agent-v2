package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 填满后保留读端但不消费，模拟下游存活却停止读取；子进程继承阻塞描述符。
func fullOutputPipe(t *testing.T) (reader, writer *os.File, filled int) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	fd := int(writer.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	// 最后补满不足一个块的空间，确保连帮助文本也无法写入。
	for _, data := range [][]byte{make([]byte, 4096), {0}} {
		for {
			n, err := syscall.Write(fd, data)
			if n > 0 {
				filled += n
			}
			if errors.Is(err, syscall.EAGAIN) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	return reader, writer, filled
}

func outputNonblocking(t *testing.T, file *os.File) bool {
	t.Helper()
	raw, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags uintptr
	var errno syscall.Errno
	if err := raw.Control(func(fd uintptr) {
		flags, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	}); err != nil || errno != 0 {
		t.Fatal("read pipe flags failed")
	}
	return flags&syscall.O_NONBLOCK != 0
}

func TestPipeOutputCancellationAndReuse(t *testing.T) {
	for _, nonblocking := range []bool{false, true} {
		name := "blocking"
		if nonblocking {
			name = "nonblocking"
		}
		t.Run(name, func(t *testing.T) {
			reader, writer, filled := fullOutputPipe(t)
			fd := int(writer.Fd())
			if err := syscall.SetNonblock(fd, nonblocking); err != nil {
				t.Fatal(err)
			}
			// 重复超时和取消，检查临时 deadline/回调没有污染后续调用。
			for _, deadline := range []bool{false, true, false} {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				want := error(context.DeadlineExceeded)
				if !deadline {
					cancel()
					ctx, cancel = context.WithCancel(context.Background())
					timer := time.AfterFunc(50*time.Millisecond, cancel)
					defer timer.Stop()
					want = context.Canceled
				}
				done := make(chan error, 1)
				go func() { done <- writeOnce(ctx, writer, []byte("x")) }()
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Errorf("wrong cancellation category: %v", err)
					}
				case <-time.After(2 * time.Second):
					cancel()
					// 旧实现会卡在 Write，释放管道并会合，不能遗留测试协程。
					_, _ = io.CopyN(io.Discard, reader, int64(filled))
					<-done
					t.Fatal("full output pipe ignored cancellation")
				}
				cancel()
				if outputNonblocking(t, writer) != nonblocking {
					t.Fatal("original pipe flags changed")
				}
			}
			if _, err := io.CopyN(io.Discard, reader, int64(filled)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := writeOnce(ctx, writer, []byte("next")); err != nil {
				t.Fatalf("next write inherited cancellation or a closed descriptor: %v", err)
			}
			var got [4]byte
			if _, err := io.ReadFull(reader, got[:]); err != nil || string(got[:]) != "next" {
				t.Fatal("pipe did not recover after cancellation")
			}
			if outputNonblocking(t, writer) != nonblocking {
				t.Fatal("successful write changed original flags")
			}
		})
	}
}

// 观察共享描述符进入非阻塞模式作为输出阶段屏障，不靠等待模型完成后 sleep 猜测。
// 读端直到子进程退出都不消费；退出必须来自取消/超时，而非恢复读取。
func assertBlockedCLI(t *testing.T, binary string, env, args []string, sig os.Signal, want string, blockedDiagnostics bool) {
	t.Helper()
	_, writer, _ := fullOutputPipe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = t.TempDir(), env
	var diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = writer, &diag
	if blockedDiagnostics {
		_, stderr, _ := fullOutputPipe(t)
		cmd.Stderr = stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !outputNonblocking(t, writer) {
		select {
		case <-done:
			t.Fatal("child exited before reaching output")
		case <-ctx.Done():
			t.Fatal("child never reached output")
		case <-ticker.C:
		}
	}
	if sig != nil {
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("child did not exit while the output pipe stayed full")
	}
	var exit *exec.ExitError
	if !errors.As(waitErr, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("expected controlled exit 1, got %v", waitErr)
	}
	if !blockedDiagnostics && !strings.Contains(diag.String(), want) {
		t.Fatalf("wrong output failure diagnostic: %s", diag.String())
	}
	assertSafe(t, diag.String())
	if outputNonblocking(t, writer) {
		t.Fatal("child left inherited output in nonblocking mode")
	}
}

func TestCLIBlockedHelpOutput(t *testing.T) {
	binary := buildCLI(t)
	// 帮助不依赖数据库或模型配置，也必须响应信号；满 stderr 不能阻止退出。
	for _, tc := range []struct {
		name string
		sig  os.Signal
		diag bool
	}{
		{"interrupt", os.Interrupt, false},
		{"terminate", syscall.SIGTERM, false},
		{"blocked stderr", os.Interrupt, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertBlockedCLI(t, binary, []string{"GORACE=halt_on_error=1"}, []string{"-h"},
				tc.sig, "write help: canceled", tc.diag)
		})
	}
}

func TestIntegrationCLIBlockedResults(t *testing.T) {
	db := testDatabase(t)
	prepareCLIIdentity(t, db)
	db.prepare(t, true)
	before := db.snapshot(t)
	binary := buildCLI(t)
	f := newFake(t, "")
	for _, tc := range []struct {
		name string
		sig  os.Signal
		want string
	}{
		{"interrupt", os.Interrupt, "canceled"},
		{"terminate", syscall.SIGTERM, "canceled"},
		{"total timeout", nil, "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := processEnv(db.dsn, f.server.URL)
			if tc.sig == nil {
				for i, value := range env {
					if strings.HasPrefix(value, "DOCUMENT_SEARCH_TIMEOUT=") {
						env[i] = "DOCUMENT_SEARCH_TIMEOUT=2s"
					}
				}
			}
			calls := f.embeds.Load()
			assertBlockedCLI(t, binary, env, []string{"-query", testSecret}, tc.sig,
				"write search results: "+tc.want, false)
			if f.embeds.Load() != calls+1 {
				t.Fatal("output cancellation retried embedding")
			}
		})
	}
	if !reflect.DeepEqual(before, db.snapshot(t)) {
		t.Fatal("output cancellation changed database")
	}
}
