package goandbypasscloudflare

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
)

func TestProcessAliveCurrentProcess(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("current process should be alive")
	}
	if processAlive(1 << 30) {
		t.Fatal("unused pid should not be alive")
	}
}

func TestBrowserProcessTreeIncludesRoot(t *testing.T) {
	b := &Browser{
		pid:  os.Getpid(),
		kind: browserKindChromium,
		cmd:  &exec.Cmd{},
	}
	tree := b.browserProcessTree()
	if len(tree) == 0 || tree[0] != os.Getpid() {
		t.Fatalf("process tree should start with the browser pid: %v", tree)
	}
}

func TestProcessChildrenIncludesCurrentProcessOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc child check is Linux-specific")
	}
	ppid := os.Getppid()
	if ppid <= 1 {
		t.Skip("test process has no inspectable parent")
	}
	children := processChildren()
	if !slices.Contains(children[ppid], os.Getpid()) {
		t.Fatalf("parent %d children do not include test process %d: %v", ppid, os.Getpid(), children[ppid])
	}
}
