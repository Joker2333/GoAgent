//go:build !linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var errUnsupported = errors.New("toolkit: secure fd-anchored tools require Linux; this platform is unsupported")

func openRoot(string) (*os.File, error)                     { return nil, errUnsupported }
func openChild(*os.File, string, bool) (*os.File, error)    { return nil, errUnsupported }
func openRelative(*os.File, string, bool) (*os.File, error) { return nil, errUnsupported }
func entryKind(*os.File, string) (string, error)            { return "", errUnsupported }
func temporary(*os.File) (*os.File, string, error)          { return nil, "", errUnsupported }
func unlinkTemp(*os.File, string) error                     { return errUnsupported }
func renameTemp(*os.File, string, string, bool) error       { return errUnsupported }
func (t *Toolkit) shell(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return failure("unsupported", errUnsupported, false)
}
