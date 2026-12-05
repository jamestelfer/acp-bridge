package crush

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MinVersion is the oldest Crush the bridge supports: the first to keep a
// model per session (charmbracelet/crush#4345).
const MinVersion = "v0.105.0"

// ErrUnsupportedVersion is returned when the server's Crush is older than
// MinVersion.
var ErrUnsupportedVersion = errors.New("unsupported crush version")

// checkVersion fails for a release older than MinVersion. A version that is
// not a release number, such as "devel" from a plain `go build` of Crush or an
// empty one, is accepted: the bridge cannot tell, and Crush decides. Only the
// release number is compared, so v0.105.0-rc.1 is supported and a
// pseudo-version from before v0.105.0, such as v0.104.1-0.20261201…, is not.
func checkVersion(v string) error {
	got, ok := releaseNumber(v)
	if !ok {
		return nil
	}
	minimum, _ := releaseNumber(MinVersion)
	for i := range got {
		if got[i] != minimum[i] {
			if got[i] < minimum[i] {
				return fmt.Errorf("%w: the server runs Crush %s; the bridge needs %s or later", ErrUnsupportedVersion, v, MinVersion)
			}
			return nil
		}
	}
	return nil
}

// releaseNumber parses the major, minor and patch numbers of a version such as
// "v0.105.0", "0.105.0" or "v0.105.1-0.20261204-abcdef".
func releaseNumber(v string) ([3]int, bool) {
	core, _, _ := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	core, _, _ = strings.Cut(core, "+")
	parts := strings.Split(core, ".")
	var out [3]int
	if len(parts) != len(out) {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
