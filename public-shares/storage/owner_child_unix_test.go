//go:build linux || openbsd

package storage

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Three real processes: test -> authority fixture -> mail fixture. SIGKILL of
// the middle process must not release the lease held by the orphaned child.
func TestOwnerInheritedSurvivesParentDeath(t *testing.T) {
	switch os.Getenv("FILEES_OWNER_INHERIT_ROLE") {
	case "mail":
		fmt.Println(os.Getpid())
		// Bound an orphan even if the controlling test fails before reading PID.
		time.Sleep(30 * time.Second)
		return
	case "authority":
		owner, err := Own(os.Getenv("FILEES_OWNER_INHERIT_ROOT"))
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		child := exec.Command(os.Args[0], "-test.run=^TestOwnerInheritedSurvivesParentDeath$")
		child.Env = append(os.Environ(), "FILEES_OWNER_INHERIT_ROLE=mail")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := owner.Inherit(child); err != nil {
			t.Fatal(err)
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		_ = child.Wait()
		return
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(os.Args[0], "-test.run=^TestOwnerInheritedSurvivesParentDeath$")
	parent.Env = append(os.Environ(), "FILEES_OWNER_INHERIT_ROLE=authority", "FILEES_OWNER_INHERIT_ROOT="+root)
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	parent.Stderr = os.Stderr
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Process.Kill(); _ = parent.Wait() }()
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- line }()
	var pid int
	select {
	case line := <-ready:
		pid, err = strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid < 1 {
			t.Fatalf("child readiness %q: %v", line, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child did not become ready")
	}
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Kill()
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()
	if owner, err := Own(root); err == nil {
		owner.Close()
		t.Fatal("orphaned mailer lost its lifetime lock")
	}
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if owner, err := Own(root); err == nil {
			owner.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lease not released after both processes died")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOwnerInheritanceRejectsInvalidAndFailedStart(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := Own(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	command := exec.Command("/filees-test-nonexistent-executable")
	if err := (*Owner)(nil).Inherit(command); err == nil {
		t.Fatal("nil owner accepted")
	}
	if err := owner.Inherit(nil); err == nil {
		t.Fatal("nil command accepted")
	}
	if err := owner.Inherit(command); err != nil {
		t.Fatal(err)
	}
	if err := owner.Inherit(command); err == nil {
		t.Fatal("duplicate inheritance accepted")
	}
	if err := command.Start(); err == nil {
		t.Fatal("missing child started")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Inherit(exec.Command("unused")); err == nil {
		t.Fatal("closed owner accepted")
	}
	next, err := Own(root)
	if err != nil {
		t.Fatal("failed start leaked lock", err)
	}
	next.Close()
}
