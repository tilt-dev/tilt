package tiltfile

import (
	"fmt"
	"runtime"
	"testing"
)

func TestTestFnDeprecated(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
test("test", "echo hi")
`)
	f.loadAssertWarnings(testDeprecationMsg)
}

func TestLocalResourceDirWithoutCmd(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
local_resource("test", serve_cmd="python server.py", dir="./foo")
`)
	f.loadErrString("'dir' only affects 'cmd', not 'serve_cmd'. Did you mean to use 'serve_dir' instead?")
}

func TestLocalResourceDirWithoutCmdNoServe(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
local_resource("test", dir="./foo")
`)
	f.loadErrString("'dir' specified but 'cmd' is empty")
}

func TestLocalResourceServeDirWithoutServeCmd(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
local_resource("test", cmd="echo hi", serve_dir="./foo")
`)
	f.loadErrString("'serve_dir' specified but 'serve_cmd' is empty")
}

func TestLocalResourceDirWithCmdWorks(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
local_resource("test", cmd="echo hi", dir="./foo")
`)
	f.load()
}

func TestLocalResourceServeDirWithServeCmdWorks(t *testing.T) {
	f := newFixture(t)

	f.file("Tiltfile", `
local_resource("test", serve_cmd="python server.py", serve_dir="./foo")
`)
	f.load()
}

func TestLocalResourceCommandBatAlias(t *testing.T) {
	for _, name := range []string{"cmd_bat", "command_bat"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.file("Tiltfile", fmt.Sprintf(`
local_resource("test", cmd="echo unix", %s="echo windows")
`, name))
			f.load()
			f.assertNumManifests(1)
			want := "echo unix"
			if runtime.GOOS == "windows" {
				want = "echo windows"
			}
			f.assertNextManifest("test", localTarget(updateCmd(f.Path(), want, nil)))
		})
	}
}

func TestLocalResourceCommandBatAliasConflict(t *testing.T) {
	f := newFixture(t)
	f.file("Tiltfile", `
local_resource("test", cmd="echo unix", cmd_bat="echo old", command_bat="echo new")
`)
	f.loadErrString("Cannot specify both cmd_bat and command_bat keyword arguments")
}
