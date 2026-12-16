package plugins

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/smartcontractkit/chainlink-common/pkg/loop"
)

func TestNewCmdFactory_RegisterSuccess(t *testing.T) {
	mockRegister := func(id string) (*RegisteredLoop, error) {
		return &RegisteredLoop{EnvCfg: loop.EnvConfig{}}, nil
	}

	cmdConfig := CmdConfig{
		ID:   "test-loop",
		Cmd:  "echo",
		Args: []string{"compat", "--config", "config.json"},
		Env:  []string{"TEST_ENV=1"},
	}

	cmdFactory, err := NewCmdFactory(mockRegister, cmdConfig)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	cmd := cmdFactory()
	if !slices.Equal(cmd.Args, []string{"echo", "compat", "--config", "config.json"}) {
		t.Errorf("Expected command 'echo compat --config config.json', got %v", cmd.Args)
	}
}

func TestNewCmdFactory_RegisterFail(t *testing.T) {
	mockRegister := func(id string) (*RegisteredLoop, error) {
		return nil, errors.New("registration failed")
	}

	cmdConfig := CmdConfig{
		ID:  "test-loop",
		Cmd: "echo",
		Env: []string{"TEST_ENV=1"},
	}

	_, err := NewCmdFactory(mockRegister, cmdConfig)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}
	if !strings.Contains(err.Error(), "failed to register") {
		t.Errorf("Unexpected error message: %v", err)
	}
}
