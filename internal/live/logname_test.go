package live_test

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// maxLogName keeps a kept log directory's name well under Windows' 260
// character path limit, with the run directories above it.
const (
	maxLogName = 80
	// logNameTail is how much of the end of a long name is kept: the case name,
	// which people glob for.
	logNameTail = 30
)

var unsafeLogName = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// logDirName turns a test name, which holds model names and subtests, into one
// directory name that is legal on every platform: characters outside
// [a-zA-Z0-9._-] become "_", and a long name keeps its start (the model) and its
// last logNameTail characters (the case) around a short hash of the whole, so
// that two long names stay apart.
func logDirName(testName string) string {
	name := strings.TrimRight(unsafeLogName.ReplaceAllString(testName, "_"), ".")
	if len(name) <= maxLogName {
		return name
	}
	sum := sha256.Sum256([]byte(testName))
	head := maxLogName - logNameTail - 2*len("-") - 8
	return name[:head] + "-" + hex.EncodeToString(sum[:4]) + "-" + name[len(name)-logNameTail:]
}

func TestLogDirNameIsLegalOnEveryPlatform(t *testing.T) {
	hostile := `TestSmoke/models/vertexai:gemini*4?"x"<y>|z\w/cancel stops.`
	assert.Equal(t, "TestSmoke_models_vertexai_gemini_4__x__y__z_w_cancel_stops", logDirName(hostile))
	assert.Equal(t, "TestSmoke_ok-1.2", logDirName("TestSmoke/ok-1.2"))
}

func TestLogDirNameOfALongTestNameIsShortDistinctAndKeepsItsModelAndCase(t *testing.T) {
	model := "TestSmoke/models/bedrock-runtime-openai:global.openai.gpt-oss-120b-1:0-with-a-long-suffix-name/"
	a, b := logDirName(model+"todos_plan"), logDirName(model+"cancel_stops_held_subagents")

	assert.LessOrEqual(t, len(a), maxLogName)
	assert.NotEqual(t, a, b)
	assert.Regexp(t, `^[a-zA-Z0-9._-]+$`, a)
	assert.True(t, strings.HasPrefix(a, "TestSmoke_models_bedrock-runtime-openai_"), a)
	assert.True(t, strings.HasSuffix(a, "todos_plan"), "a glob on the case still matches: %s", a)
	assert.True(t, strings.HasSuffix(b, "cancel_stops_held_subagents"), b)

	start, end := strings.Repeat("s", 40), strings.Repeat("e", 30)
	assert.NotEqual(t, logDirName(start+"MIDDLE-ONE"+end), logDirName(start+"MIDDLE-TWO"+end),
		"names that differ only between the kept start and the kept end stay apart")
}
