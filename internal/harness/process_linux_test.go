package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLocalKillsProcessGroup(t *testing.T) {
	pkg := helperPackage(t, "tree")
	pkg.TimeoutSeconds = 1
	r := (Local{}).Run(context.Background(), pkg)
	pid, err := strconv.Atoi(r.Output)
	if err != nil || r.Error != context.DeadlineExceeded.Error() {
		t.Fatalf("unexpected result: %+v", r)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	// Orphans may remain zombies until the host's init process reaps them.
	deadline := time.Now().Add(time.Second)
	for {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if fields := strings.Fields(string(stat)[strings.LastIndex(string(stat), ")")+1:]); len(fields) > 0 && fields[0] == "Z" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendant %d still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
