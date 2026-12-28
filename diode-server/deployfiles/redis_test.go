package deployfiles_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The compose file starts Redis through a shell, so a password with a space or a shell character must stay one argument.
func TestComposeStartsRedisWithThePasswordAsOneArgument(t *testing.T) {
	password := `pa ss*w;$x"'`
	source, err := os.ReadFile(composeFile)
	require.NoError(t, err)
	var compose struct {
		Services struct {
			Redis struct {
				Command []string `yaml:"command"`
			} `yaml:"redis"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(source, &compose))
	command := compose.Services.Redis.Command
	require.Len(t, command, 3, "a shell, -c and the command line")
	stubDir := t.TempDir()
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "redis-server"), []byte(stub), 0o700))

	// Compose turns $$ into $ before it starts the container.
	cmd := exec.Command(command[0], command[1], strings.ReplaceAll(command[2], "$$", "$"))
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH"), "REDIS_PASSWORD=" + password, "REDIS_PORT=6378"}
	out, err := cmd.Output()

	require.NoError(t, err)
	require.Contains(t, string(out), "--requirepass\n"+password+"\n--port\n6378\n")
}
