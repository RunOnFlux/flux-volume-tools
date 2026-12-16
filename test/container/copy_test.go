//go:build docker

package container

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// Copying one volume into another, as FluxOS shrinks a volume: the old volume
// read-only at /s, the new one at /d, in a container configured as the executor
// configures every container it runs. The command is the one FluxOS runs, for
// every pass while the app runs and once more with it stopped.
const copyCommand = `rsync -aHAX --numeric-ids --delete --inplace --sparse -x /s/ /d/`

// The pass FluxOS makes with the app stopped: the copy again, then every file whose
// inode changed in the last $1 minutes compared byte for byte.
const lastPassCommand = `set -o pipefail
` + copyCommand + ` || exit $?
cd /s
find . -xdev -type f -cmin "-$1" -print0 | rsync -aHAX --numeric-ids --delete --inplace --sparse -x --checksum --from0 --files-from=- /s/ /d/`

func copyConfig(source, destination string) []string {
	config := executorConfig(destination)
	for index, arg := range config {
		if arg == destination+":/work" {
			config[index] = destination + ":/d"
		}
		if arg == "/work" {
			config[index] = "/d"
		}
	}
	// FSETID keeps a setgid bit on a folder whose group is not the copier's; the
	// kernel clears it otherwise.
	return append(config, "--cap-add", "FSETID", "--volume", source+":/s:ro")
}

func run(t *testing.T, argv []string) outcome {
	t.Helper()
	cmd := exec.Command("docker", append([]string{"run"}, argv...)...)
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	err := cmd.Run()
	result := outcome{output: combined.String()}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("could not run the container: %v\n%s", err, result.output)
		}
		result.exit = exitErr.ExitCode()
	}
	return result
}

func copyVolume(t *testing.T, source, destination string) outcome {
	t.Helper()
	argv := append(copyConfig(source, destination), image(), "sh", "-c", copyCommand+`; echo "RSYNC_EXIT=$?"`)
	result := run(t, argv)
	if !strings.Contains(result.output, "RSYNC_EXIT=0") {
		t.Fatalf("the copy failed:\n%s", result.output)
	}
	return result
}

// The image's own tools cannot write an xattr or an ACL, and an app's data has
// both. The seeding image adds the tools to set and read them; it runs with
// docker's default capabilities, as an app's own container does. It is built for
// the platform of the image under test, which need not be the host's, and a
// failed build fails every test that needs it.
var (
	seedImageOnce sync.Once
	seedImageErr  error
)

func seedImage(t *testing.T) string {
	t.Helper()
	const name = "flux-volume-tools-seed:test"
	seedImageOnce.Do(func() {
		platform, err := exec.Command("docker", "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image()).Output()
		if err != nil {
			seedImageErr = fmt.Errorf("could not read the platform of %s: %v", image(), err)
			return
		}
		build := exec.Command("docker", "build", "-q", "--platform", strings.TrimSpace(string(platform)), "-t", name, "-")
		build.Stdin = strings.NewReader("FROM " + image() + "\nRUN apk add --no-cache attr acl\n")
		if out, err := build.CombinedOutput(); err != nil {
			seedImageErr = fmt.Errorf("could not build the seeding image: %v\n%s", err, out)
		}
	})
	if seedImageErr != nil {
		t.Fatal(seedImageErr)
	}
	return name
}

// asApp runs a script with docker's default capabilities, source at /s and,
// when given, destination at /d.
func asApp(t *testing.T, source, destination, script string) string {
	t.Helper()
	argv := []string{"--rm", "--volume", source + ":/s"}
	if destination != "" {
		argv = append(argv, "--volume", destination+":/d")
	}
	argv = append(argv, seedImage(t), "sh", "-ec", script)
	result := run(t, argv)
	if result.exit != 0 {
		t.Fatalf("script failed (exit %d):\n%s\n%s", result.exit, script, result.output)
	}
	return result.output
}

// Everything a volume holds that a copy must keep, one line per entry, readable
// the same way from either side.
const describe = `
cd "$1"
find . -mindepth 1 ! -path './lost+found*' -printf '%p %y %U:%G %m %n %s %l\n' | sort
getfattr -R -d -m - --absolute-names . 2>/dev/null | grep -v '^$' | sort
getfacl -R -p . 2>/dev/null | grep -v '^#' | grep -v '^$' | sort
`

const appData = `
cd /s
printf 'owned by www-data\n' > web.txt; chown 33:33 web.txt; chmod 0640 web.txt
ln web.txt web-link.txt
ln -s web.txt web-symlink
mkdir shared; chown 1000:1000 shared; chmod 2775 shared
printf 'in a setgid folder\n' > shared/inside; chown 1000:1000 shared/inside
printf 'setuid\n' > runner; chmod 4755 runner
setfattr -n user.flux -v kept web.txt
printf 'acl\n' > acl.txt; setfacl -m u:1234:r acl.txt
truncate -s 64M holes.db; printf 'tail' >> holes.db
mkfifo pipe
mkdir empty
`

func TestCopyKeepsWhatAnAppVolumeHolds(t *testing.T) {
	source, destination := volumeDir(t), volumeDir(t)
	asApp(t, source, "", appData)

	copyVolume(t, source, destination)

	want := asApp(t, source, "", "set -- /s\n"+describe)
	got := asApp(t, destination, "", "set -- /s\n"+describe)
	if got != want {
		t.Errorf("the copy differs from the volume\nvolume:\n%s\ncopy:\n%s", want, got)
	}

	links := asApp(t, destination, "", `stat -c %i /s/web.txt /s/web-link.txt | uniq | wc -l`)
	if strings.TrimSpace(lastLine(links)) != "1" {
		t.Errorf("a hard link became two files:\n%s", links)
	}

	// 64 MiB of hole and four bytes: the copy holds a block or two, not the hole.
	used := asApp(t, destination, "", `du -k /s/holes.db | cut -f1`)
	if kib := strings.TrimSpace(lastLine(used)); len(kib) > 3 {
		t.Errorf("the sparse file takes %s KiB in the copy", kib)
	}
}

// A later pass makes the copy match the volume again: what went is removed, what
// is new arrives, and a changed file is rewritten where it is.
func TestCopyAgainCatchesUp(t *testing.T) {
	source, destination := volumeDir(t), volumeDir(t)
	asApp(t, source, "", `cd /s; printf 'first\n' > kept.txt; printf 'old\n' > gone.txt; mkdir dir; printf 'x\n' > dir/f`)
	copyVolume(t, source, destination)
	before := lastLine(asApp(t, destination, "", `stat -c %i /s/kept.txt`))

	asApp(t, source, "", `cd /s; sleep 1; printf 'second\n' > kept.txt; rm gone.txt; rm -r dir; printf 'new\n' > new.txt`)
	copyVolume(t, source, destination)

	want := asApp(t, source, "", "set -- /s\n"+describe+"\ncat /s/kept.txt")
	got := asApp(t, destination, "", "set -- /s\n"+describe+"\ncat /s/kept.txt")
	if got != want {
		t.Errorf("the second pass left the copy different\nvolume:\n%s\ncopy:\n%s", want, got)
	}
	if after := lastLine(asApp(t, destination, "", `stat -c %i /s/kept.txt`)); after != before {
		t.Errorf("kept.txt was replaced (inode %s, then %s), not rewritten in place", before, after)
	}
}

// The copy reads the old volume and nothing else: it cannot write there.
func TestCopyCannotWriteTheOldVolume(t *testing.T) {
	source, destination := volumeDir(t), volumeDir(t)
	argv := append(copyConfig(source, destination), image(), "sh", "-c", `touch /s/written; echo "TOUCH_EXIT=$?"`)
	result := run(t, argv)
	if strings.Contains(result.output, "TOUCH_EXIT=0") {
		t.Errorf("the copy wrote to the old volume:\n%s", result.output)
	}
}

// A file rewritten at its old size with its modification time put back (cp -p,
// touch -r, a restore) looks unchanged to a copy pass; the last pass copies it.
func TestLastPassCopiesARewriteThatKeepsItsModificationTime(t *testing.T) {
	source, destination := volumeDir(t), volumeDir(t)
	asApp(t, source, "", `head -c 4096 /dev/urandom > /s/same; touch -d '2026-01-01 00:00' /s/same`)
	copyVolume(t, source, destination)

	asApp(t, source, "", `touch -r /s/same /tmp/ref; head -c 4096 /dev/urandom > /tmp/new; cat /tmp/new > /s/same; touch -r /tmp/ref /s/same`)
	sum := func(dir string) string { return lastLine(asApp(t, dir, "", `md5sum < /s/same`)) }
	rewritten := sum(source)

	copyVolume(t, source, destination)
	if sum(destination) == rewritten {
		t.Fatal("fixture: a copy pass already copied the rewrite, so this test cannot tell the last pass apart")
	}

	argv := append(copyConfig(source, destination), image(), "sh", "-c", lastPassCommand+`
echo "LAST_PASS_EXIT=$?"`, "last", "2")
	if result := run(t, argv); !strings.Contains(result.output, "LAST_PASS_EXIT=0") {
		t.Fatalf("the last pass failed:\n%s", result.output)
	}
	if got := sum(destination); got != rewritten {
		t.Errorf("the last pass left the copy at %s, the volume holds %s", got, rewritten)
	}
}
