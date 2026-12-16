//go:build docker

package container

import (
	"strings"
	"testing"
)

// Each of these is the implementation the executor relies on. A change in
// Alpine's packaging fails here rather than shipping a busybox applet that is
// missing a flag the operations depend on.
func TestToolchainIsTheExpectedImplementation(t *testing.T) {
	volume := volumeDir(t)

	cases := []struct {
		name    string
		command string
		want    string
		why     string
	}{
		{
			name:    "unzip is Info-ZIP",
			command: "unzip -v",
			want:    "Info-ZIP",
			why:     "busybox's applet has no zip64 support, capping archives at 4 GB",
		},
		{
			name:    "tar supports --no-same-owner",
			command: "tar --help 2>&1",
			want:    "no-same-owner",
			why:     "without it an archive's recorded uids land verbatim on the volume",
		},
		// The IMPLEMENTATION, not a flag. This case used to grep `cp --help` for
		// -T, which busybox also lists and also implements - so it passed with
		// coreutils dropped, which is the one thing it exists to catch. What the
		// image actually depends on here is predictable GNU behaviour rather than
		// a flag that is missing, so predictability is what has to be asserted.
		{
			name:    "cp is GNU coreutils",
			command: "cp --version 2>&1",
			want:    "GNU coreutils",
			why:     "busybox's applet accepts the same flags and does not behave identically",
		},
		// Guaranteed by the same package, and asserted for the same reason. The
		// executor does not invoke it - a move is a publish whose source is
		// already the result, so flux-op renames rather than shelling out - but
		// the image promises it, and a promise nothing checks is how the one
		// above came to be vacuous.
		{
			name:    "mv is GNU coreutils",
			command: "mv --version 2>&1",
			want:    "GNU coreutils",
			why:     "the Contract names it, so something has to hold the image to it",
		},
		{
			name:    "rsync keeps ACLs and xattrs",
			command: "rsync --version | grep -qw ACLs && rsync --version | grep -qw xattrs && echo rsync-keeps-both",
			want:    "rsync-keeps-both",
			why:     "copying a volume into a smaller one has to keep both, and an rsync built without them drops them silently",
		},
		{
			name:    "find is GNU findutils",
			command: "find --version 2>&1",
			want:    "GNU findutils",
			why:     "a copy's last pass picks files by -cmin, which busybox's applet does not have",
		},
		{
			name:    "zip is present",
			command: "command -v zip",
			want:    "zip",
			why:     "busybox has no zip applet at all, and creating archives is half of what this image is for",
		},
		{
			name:    "gzip is present",
			command: "command -v gzip",
			want:    "gzip",
			why:     "tar -czf needs it",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := inContainer(t, volume, "", testCase.command)
			if !strings.Contains(result.output, testCase.want) {
				t.Errorf("no %q in the output - %s\n%s", testCase.want, testCase.why, result.output)
			}
		})
	}
}

// -T has to actually refuse to recurse into an existing destination, not merely
// be accepted as a flag.
//
// This proves the BEHAVIOUR the copy operation depends on, and it is worth
// having for that - but it is not a coreutils detector: busybox implements -T
// and passes this too. What tells the two apart is the version assertion above.
func TestCopyDoesNotNestIntoAnExistingDestination(t *testing.T) {
	volume := volumeDir(t)
	seed(t, volume, `mkdir -p /work/src /work/dst && echo hi > /work/src/f`)

	result := inContainer(t, volume, "", `cp -a -T /work/src /work/dst`)
	if result.exit != 0 {
		t.Fatalf("exit %d:\n%s", result.exit, result.output)
	}

	if !exists(t, volume, "dst/f") {
		t.Error("the copy did not land")
	}
	if exists(t, volume, "dst/src") {
		t.Error("the copy nested inside the destination instead of becoming it")
	}
}

// The constraints every other test here runs under are worth asserting once,
// because the value of the rest depends on them being real: flux-op needs no
// writable space of its own beyond the volume, and it cannot reach anything.
//
// Reachability is asserted as the absence of a routable address rather than by
// counting interfaces - a container with no network still gets tunl0 and
// ip6tnl0, which the kernel creates in every fresh network namespace and which
// carry no address and no route.
func TestFluxOpRunsUnderTheExecutorConfiguration(t *testing.T) {
	volume := volumeDir(t)

	result := inContainer(t, volume, "", `
		flux-op 2>&1 | head -1
		echo "writable-rootfs=$(touch /probe 2>/dev/null && echo yes || echo no)"
		echo "routable-addresses=$(ip -o addr show scope global 2>/dev/null | wc -l)"
		echo "routes=$(ip route 2>/dev/null | wc -l)"
		echo "writable-volume=$(touch /work/probe 2>/dev/null && echo yes || echo no)"
	`)

	for _, want := range []string{
		"flux-op: usage",
		"writable-rootfs=no",
		"routable-addresses=0",
		"routes=0",
		// The one thing an operation may write, and the only thing mounted.
		"writable-volume=yes",
	} {
		if !strings.Contains(result.output, want) {
			t.Errorf("expected %q under the executor's configuration:\n%s", want, result.output)
		}
	}
}
