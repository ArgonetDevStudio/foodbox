//go:build unix

package writerlock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const helperEnvironment = "FOODBOX_WRITERLOCK_HELPER_DIR"

func TestTryAcquireIsExclusiveBetweenOpenFiles(t *testing.T) {
	directory := t.TempDir()
	first, second := New(directory), New(directory)

	acquired, err := first.TryAcquire()
	if err != nil || !acquired {
		t.Fatalf("first TryAcquire = %v, %v; want true, nil", acquired, err)
	}
	acquired, err = first.TryAcquire()
	if err != nil || !acquired {
		t.Fatalf("repeated TryAcquire = %v, %v; want true, nil", acquired, err)
	}
	acquired, err = second.TryAcquire()
	if err != nil || acquired {
		t.Fatalf("second TryAcquire while held = %v, %v; want false, nil", acquired, err)
	}
	if second.Held() {
		t.Fatal("second lock reports held")
	}

	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	acquired, err = second.TryAcquire()
	if err != nil || !acquired {
		t.Fatalf("second TryAcquire after release = %v, %v; want true, nil", acquired, err)
	}
	t.Cleanup(func() { _ = second.Release() })

	info, err := os.Lstat(filepath.Join(directory, Filename))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode = %v, want regular 0600", info.Mode())
	}
}

func TestVerifyDetectsDeletedAndReplacedLockFile(t *testing.T) {
	for _, test := range []struct {
		name    string
		replace func(t *testing.T, path string)
	}{
		{name: "deleted", replace: func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "recreated", replace: func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "renamed over", replace: func(t *testing.T, path string) {
			replacement := path + ".new"
			if err := os.WriteFile(replacement, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			lock := New(directory)
			if acquired, err := lock.TryAcquire(); err != nil || !acquired {
				t.Fatalf("TryAcquire = %v, %v", acquired, err)
			}
			t.Cleanup(func() { _ = lock.Release() })
			if err := lock.Verify(); err != nil {
				t.Fatalf("Verify before replacement = %v", err)
			}

			test.replace(t, lock.Path())

			if err := lock.Verify(); !errors.Is(err, ErrLost) {
				t.Fatalf("Verify after replacement = %v, want ErrLost", err)
			}
		})
	}
}

func TestTryAcquireRejectsUnsafeLockPaths(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		directory := t.TempDir()
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(directory, Filename)); err != nil {
			t.Fatal(err)
		}
		assertAcquireError(t, New(directory))
	})
	t.Run("fifo", func(t *testing.T) {
		directory := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(directory, Filename), 0o600); err != nil {
			t.Fatal(err)
		}
		assertAcquireError(t, New(directory))
	})
	t.Run("directory", func(t *testing.T) {
		directory := t.TempDir()
		if err := os.Mkdir(filepath.Join(directory, Filename), 0o700); err != nil {
			t.Fatal(err)
		}
		assertAcquireError(t, New(directory))
	})
	t.Run("missing directory", func(t *testing.T) {
		assertAcquireError(t, New(filepath.Join(t.TempDir(), "missing")))
	})
}

func TestTryAcquireFailsClosedWhenLockFileIsInaccessible(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not restrict root")
	}
	t.Run("unreadable lock file", func(t *testing.T) {
		directory := t.TempDir()
		path := filepath.Join(directory, Filename)
		if err := os.WriteFile(path, nil, 0o000); err != nil {
			t.Fatal(err)
		}
		assertAcquireError(t, New(directory))
	})
	t.Run("unwritable directory without lock file", func(t *testing.T) {
		directory := t.TempDir()
		if err := os.Chmod(directory, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
		assertAcquireError(t, New(directory))
	})
	t.Run("read-only existing lock file", func(t *testing.T) {
		directory := t.TempDir()
		path := filepath.Join(directory, Filename)
		if err := os.WriteFile(path, nil, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
		lock := New(directory)
		acquired, err := lock.TryAcquire()
		if err != nil || !acquired {
			t.Fatalf("TryAcquire on readable lock file = %v, %v; want true, nil", acquired, err)
		}
		_ = lock.Release()
	})
}

func assertAcquireError(t *testing.T, lock *Lock) {
	t.Helper()
	acquired, err := lock.TryAcquire()
	if err == nil || acquired {
		t.Fatalf("TryAcquire = %v, %v; want false with an error", acquired, err)
	}
	if lock.Held() {
		t.Fatal("lock reports held after a failed acquisition")
	}
}

func TestRunStaysStandbyUntilLockIsReleased(t *testing.T) {
	directory := t.TempDir()
	holder := New(directory)
	if acquired, err := holder.TryAcquire(); err != nil || !acquired {
		t.Fatalf("holder TryAcquire = %v, %v", acquired, err)
	}

	var role Role
	var calls atomic.Int32
	promoted := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	lock := New(directory)
	go func() {
		result <- Run(ctx, lock, &role, 10*time.Millisecond, nil, func(workContext context.Context) error {
			if !role.IsWriter() {
				t.Error("work started before role became writer")
			}
			calls.Add(1)
			close(promoted)
			<-workContext.Done()
			return nil
		})
	}()

	time.Sleep(100 * time.Millisecond)
	if role.IsWriter() || calls.Load() != 0 {
		t.Fatalf("standby promoted while lock was held: writer=%v calls=%d", role.IsWriter(), calls.Load())
	}

	released := time.Now()
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-promoted:
	case <-time.After(2 * time.Second):
		t.Fatal("standby did not promote after release")
	}
	if elapsed := time.Since(released); elapsed > time.Second {
		t.Fatalf("promotion took %v", elapsed)
	}

	cancel()
	if err := <-result; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("work calls = %d, want 1", calls.Load())
	}
	if !lock.Held() {
		t.Fatal("Run released the lock on shutdown; process exit must release it")
	}
	_ = lock.Release()
}

func TestRunReportsLockErrorsButNotContention(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "db")
	var role Role
	promoted := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- Run(ctx, New(directory), &role, 10*time.Millisecond, nil, func(workContext context.Context) error {
			close(promoted)
			<-workContext.Done()
			return nil
		})
	}()

	waitFor(t, func() bool { return role.Err() != nil }, "lock error was not reported")
	if role.IsWriter() {
		t.Fatal("role became writer while the lock could not be opened")
	}

	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	holder := New(directory)
	if acquired, err := holder.TryAcquire(); err != nil || !acquired {
		t.Fatalf("holder TryAcquire = %v, %v", acquired, err)
	}
	waitFor(t, func() bool { return role.Err() == nil }, "contention was reported as a lock error")
	if role.IsWriter() {
		t.Fatal("role became writer while another instance held the lock")
	}

	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-promoted:
	case <-time.After(2 * time.Second):
		t.Fatal("standby did not promote after the lock became available")
	}
	if role.Err() != nil {
		t.Fatalf("writer reports lock error %v", role.Err())
	}
	cancel()
	if err := <-result; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func waitFor(t *testing.T, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRunCancelledWhileStandbyNeverStartsWork(t *testing.T) {
	directory := t.TempDir()
	holder := New(directory)
	if acquired, err := holder.TryAcquire(); err != nil || !acquired {
		t.Fatalf("holder TryAcquire = %v, %v", acquired, err)
	}
	defer holder.Release()

	var role Role
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := Run(ctx, New(directory), &role, 5*time.Millisecond, nil, func(context.Context) error {
		t.Error("work started without the lock")
		return nil
	})
	if err != nil || role.IsWriter() {
		t.Fatalf("Run = %v, writer=%v; want nil, false", err, role.IsWriter())
	}
}

func TestRunDemotesAndStopsWorkWhenLockIsLost(t *testing.T) {
	directory := t.TempDir()
	var role Role
	workStopped := make(chan struct{})
	started := make(chan struct{})
	result := make(chan error, 1)
	lock := New(directory)
	go func() {
		result <- Run(context.Background(), lock, &role, 10*time.Millisecond, nil, func(workContext context.Context) error {
			close(started)
			<-workContext.Done()
			close(workStopped)
			return workContext.Err()
		})
	}()
	<-started
	if err := os.Remove(lock.Path()); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-result:
		if !errors.Is(err, ErrLost) {
			t.Fatalf("Run = %v, want ErrLost", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not notice the lost lock")
	}
	select {
	case <-workStopped:
	default:
		t.Fatal("Run returned before work stopped")
	}
	if role.IsWriter() {
		t.Fatal("role remains writer after the lock was lost")
	}
	_ = lock.Release()
}

func TestRunReturnsWorkError(t *testing.T) {
	want := errors.New("scheduler failed")
	var role Role
	lock := New(t.TempDir())
	defer lock.Release()
	err := Run(context.Background(), lock, &role, time.Second, nil, func(context.Context) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("Run = %v, want %v", err, want)
	}
}

func TestRepeatedPromotionAndDemotionKeepsOneWriter(t *testing.T) {
	directory := t.TempDir()
	var writers atomic.Int32
	var maximum atomic.Int32
	promotions := make(chan int, 64)

	type contender struct {
		lock   *Lock
		role   *Role
		cancel context.CancelFunc
		result chan error
	}
	start := func(index int) *contender {
		ctx, cancel := context.WithCancel(context.Background())
		current := &contender{lock: New(directory), role: &Role{}, cancel: cancel, result: make(chan error, 1)}
		go func() {
			current.result <- Run(ctx, current.lock, current.role, 2*time.Millisecond, nil, func(workContext context.Context) error {
				count := writers.Add(1)
				defer writers.Add(-1)
				for {
					seen := maximum.Load()
					if count <= seen || maximum.CompareAndSwap(seen, count) {
						break
					}
				}
				promotions <- index
				<-workContext.Done()
				return nil
			})
		}()
		return current
	}
	stopWriter := func(current *contender) {
		current.cancel()
		if err := <-current.result; err != nil {
			t.Fatalf("writer Run = %v", err)
		}
		_ = current.lock.Release()
	}

	contenders := []*contender{start(0), start(1), start(2)}
	next := len(contenders)
	for cycle := 0; cycle < 40; cycle++ {
		var index int
		select {
		case index = <-promotions:
		case <-time.After(2 * time.Second):
			t.Fatalf("cycle %d: no promotion", cycle)
		}
		for position, current := range contenders {
			if position != index && current != nil && current.role.IsWriter() {
				t.Fatalf("cycle %d: contenders %d and %d are both writer", cycle, index, position)
			}
		}
		stopWriter(contenders[index])
		contenders[index] = nil
		contenders = append(contenders, start(next))
		next++
	}
	for _, current := range contenders {
		if current != nil {
			current.cancel()
			<-current.result
			_ = current.lock.Release()
		}
	}
	if maximum.Load() != 1 {
		t.Fatalf("maximum concurrent writers = %d, want 1", maximum.Load())
	}
}

func TestProcessesElectOneWriterAndPromoteAfterExit(t *testing.T) {
	directory := t.TempDir()
	helpers := make([]*lockHelper, 4)
	for index := range helpers {
		helpers[index] = startLockHelper(t, directory)
	}

	writer := waitForSingleWriter(t, helpers, nil)
	time.Sleep(200 * time.Millisecond)
	assertWriterCount(t, helpers, 1)

	killed := time.Now()
	if err := writer.command.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = writer.command.Wait()
	writer.exited.Store(true)
	next := waitForSingleWriter(t, helpers, writer)
	t.Logf("promotion after SIGKILL took %v", next.promotedAt().Sub(killed))
	if next.promotedAt().Sub(killed) > 2*time.Second {
		t.Fatalf("promotion after SIGKILL took %v", next.promotedAt().Sub(killed))
	}

	terminated := time.Now()
	if err := next.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := next.command.Wait(); err != nil {
		t.Fatalf("writer did not exit cleanly on SIGTERM: %v", err)
	}
	next.exited.Store(true)
	last := waitForSingleWriter(t, helpers, writer, next)
	if last.promotedAt().Sub(terminated) > 2*time.Second {
		t.Fatalf("promotion after SIGTERM took %v", last.promotedAt().Sub(terminated))
	}
	time.Sleep(200 * time.Millisecond)
	assertWriterCount(t, helpers, 1)
}

type lockHelper struct {
	command  *exec.Cmd
	promoted atomic.Int64
	exited   atomic.Bool
}

func (helper *lockHelper) promotedAt() time.Time {
	return time.Unix(0, helper.promoted.Load())
}

func (helper *lockHelper) isWriter() bool {
	return helper.promoted.Load() != 0 && !helper.exited.Load()
}

func startLockHelper(t *testing.T, directory string) *lockHelper {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestWriterLockProcessHelper$")
	command.Env = append(os.Environ(), helperEnvironment+"="+directory)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	helper := &lockHelper{command: command}
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == "WRITER" {
				helper.promoted.Store(time.Now().UnixNano())
			}
		}
	}()
	t.Cleanup(func() {
		if !helper.exited.Load() {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	return helper
}

func waitForSingleWriter(t *testing.T, helpers []*lockHelper, excluded ...*lockHelper) *lockHelper {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var found []*lockHelper
		for _, helper := range helpers {
			skip := false
			for _, other := range excluded {
				skip = skip || helper == other
			}
			if !skip && helper.isWriter() {
				found = append(found, helper)
			}
		}
		if len(found) > 1 {
			t.Fatalf("%d helper processes became writer", len(found))
		}
		if len(found) == 1 {
			return found[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no helper process became writer")
	return nil
}

func assertWriterCount(t *testing.T, helpers []*lockHelper, want int) {
	t.Helper()
	count := 0
	for _, helper := range helpers {
		if helper.isWriter() {
			count++
		}
	}
	if count != want {
		t.Fatalf("live writer processes = %d, want %d", count, want)
	}
}

func TestWriterLockProcessHelper(t *testing.T) {
	directory := os.Getenv(helperEnvironment)
	if directory == "" {
		t.Skip("helper process only")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	var role Role
	err := Run(ctx, New(directory), &role, 20*time.Millisecond, nil, func(workContext context.Context) error {
		fmt.Println("WRITER")
		<-workContext.Done()
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
