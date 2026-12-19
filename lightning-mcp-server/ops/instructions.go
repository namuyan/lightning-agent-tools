package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// MaxInstructionsBytes caps the size of AGENT.md served to the agent.
const MaxInstructionsBytes = 256 << 10

// InstructionsInfo identifies the installed AGENT.md (version line and a
// short content hash), so a run can tell which instructions it followed.
type InstructionsInfo struct {
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256,omitempty"` // first 12 hex digits
	Error   string `json:"error,omitempty"`
}

// Instructions is AGENT.md as installed on the server.
type Instructions struct {
	InstructionsInfo
	Content string `json:"content"`
}

var versionRe = regexp.MustCompile(`(?m)^Version:\s*(\S+)`)

// ReadInstructions reads AGENT.md from the server (the deployed copy, not
// the repository), so that the instructions always match the deployed code.
func ReadInstructions(path string) (Instructions, error) {
	if path == "" {
		return Instructions{}, fmt.Errorf("no instructions file is configured on the server")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Instructions{}, fmt.Errorf("instructions file not readable on the server: %v", err)
	}
	if len(b) > MaxInstructionsBytes {
		return Instructions{}, fmt.Errorf("instructions file is too large (%d bytes)", len(b))
	}
	if strings.TrimSpace(string(b)) == "" {
		return Instructions{}, fmt.Errorf("instructions file is empty")
	}
	sum := sha256.Sum256(b)
	in := Instructions{Content: string(b)}
	in.SHA256 = hex.EncodeToString(sum[:])[:12]
	if m := versionRe.FindSubmatch(b); m != nil {
		in.Version = string(m[1])
	}
	return in, nil
}

// InstructionsInfoOf returns the version and hash of the installed
// AGENT.md, or an error description (never fails).
func InstructionsInfoOf(path string) *InstructionsInfo {
	if path == "" {
		return nil
	}
	in, err := ReadInstructions(path)
	if err != nil {
		return &InstructionsInfo{Error: err.Error()}
	}
	return &in.InstructionsInfo
}
