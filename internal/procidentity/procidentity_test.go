package procidentity

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for a long-lived child process.
func TestMain(m *testing.M) {
	if os.Getenv("PROCIDENTITY_TEST_CHILD") != "" {
		_, _ = io.Copy(io.Discard, os.Stdin) // until the parent ends it
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startChild(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "PROCIDENTITY_TEST_CHILD=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// exited is a pid whose process ran, exited and was reaped.
func exited(t *testing.T) int {
	t.Helper()
	// The child reads its stdin to the end, and here that is at once.
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "PROCIDENTITY_TEST_CHILD=1")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func check(t *testing.T, pid int, recorded string, want Verdict) {
	t.Helper()
	if got := Check(pid, recorded); got != want {
		t.Fatalf("Check(%d, %q) = %v, want %v", pid, recorded, got, want)
	}
}

func TestIdentityOfThisProcess(t *testing.T) {
	id, err := Current()
	if err != nil || id == "" {
		t.Fatalf("Current() = %q, %v", id, err)
	}
	check(t, os.Getpid(), id, Same)
}

// What an observer concludes must not follow the observer's own environment:
// identity once came from `ps` text, which follows both.
func TestIdentityDoesNotDependOnTheObserversEnvironment(t *testing.T) {
	id, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range [][2]string{
		{"TZ", "America/Los_Angeles"}, {"TZ", "Asia/Shanghai"},
		{"LANG", "zh_CN.UTF-8"}, {"LANG", "C"}, {"LC_ALL", "fr_FR.UTF-8"},
	} {
		t.Setenv(env[0], env[1])
		if got, err := Current(); err != nil || got != id {
			t.Fatalf("under %s=%s this process's identity is %q, %v; it was %q", env[0], env[1], got, err, id)
		}
		check(t, os.Getpid(), id, Same)
	}
}

func TestCheckTellsAnotherProcessApart(t *testing.T) {
	parent, err := Of(os.Getppid())
	if err != nil {
		t.Fatal(err)
	}
	check(t, os.Getpid(), parent, Different)
}

func TestCheckFollowsAChildThroughItsExit(t *testing.T) {
	child := startChild(t)
	pid := child.Process.Pid
	id, err := Of(pid)
	if err != nil {
		t.Fatal(err)
	}
	check(t, pid, id, Same)

	// Exited and not reaped yet: nothing runs under the pid any more.
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for Check(pid, id) != Gone {
		if time.Now().After(deadline) {
			t.Fatalf("Check of a killed, unreaped child = %v, want %v", Check(pid, id), Gone)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, err := Of(pid); err == nil {
		t.Fatalf("Of(a killed, unreaped child) = %q, want an error", got)
	}

	_ = child.Wait()
	check(t, pid, id, Gone)
}

func TestCheckWithNothingRecorded(t *testing.T) {
	check(t, os.Getpid(), "", Uncertain)
	check(t, os.Getpid(), "  ", Uncertain)
	check(t, exited(t), "", Gone)
}

// An identity Check cannot read is no ground for calling a running process
// another one.
func TestCheckDoesNotJudgeWhatItCannotCompare(t *testing.T) {
	check(t, os.Getpid(), "definitely-not-the-current-process", Uncertain)
	check(t, os.Getpid(), "some-later-format:12345", Uncertain)
	check(t, exited(t), "some-later-format:12345", Gone)
}

func TestCheckWhenTheProcessTableWillNotAnswer(t *testing.T) {
	id, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { observe = platformObserve })
	observe = func(int) observation { return observation{present: true} }
	check(t, os.Getpid(), id, Uncertain)
	if got, err := Of(os.Getpid()); err == nil {
		t.Fatalf("Of() = %q, want an error", got)
	}
}

func TestInvalidPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if got, err := Of(pid); err == nil {
			t.Fatalf("Of(%d) = %q, want an error", pid, got)
		}
		check(t, pid, "anything", Gone)
	}
	if got, err := Of(exited(t)); err == nil {
		t.Fatalf("Of(an exited process) = %q, want an error", got)
	}
}
