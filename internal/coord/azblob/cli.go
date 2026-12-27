package azblob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// A person at a laptop has the login of az. It is used only where this
// variable, which the SDK of Azure has as well, asks for it by this name: az is
// a program with settings of its own, and nothing starts it by itself.
const (
	cliVariable = "AZURE_TOKEN_CREDENTIALS"
	cliValue    = "AzureCLICredential"
)

func checkCLI() error {
	if v := os.Getenv(cliVariable); !strings.EqualFold(v, cliValue) {
		return errtext.Errorf("%s is %s, and tfbraid knows only %s there, for the login of az. Unset it for the others", cliVariable, errtext.Name(v), cliValue)
	}
	return nil
}

// UsesCLI reports whether the environment asks for the login of az.
func UsesCLI() bool {
	return os.Getenv(EmulatorVariable) == "" && strings.EqualFold(os.Getenv(cliVariable), cliValue)
}

// findCLI returns az itself, and the directory with its settings and its login,
// which decide what it starts and where it sends what it has. LookPath takes no
// program of the current directory.
func findCLI() (az, settings string, err error) {
	az, err = exec.LookPath("az")
	if err != nil {
		return "", "", forGood(fmt.Errorf("%s asks for the login of az, and az is not installed, or not in PATH: %w", cliVariable, err))
	}
	dir := os.Getenv("AZURE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		dir = filepath.Join(home, ".azure")
	}
	return az, dir, nil
}

// tokenOfCLI starts az, without a shell. What az prints has the token, or can
// have names of the account, so it is not repeated anywhere.
func tokenOfCLI(ctx context.Context, audience string) (tokens.Token, error) {
	az, _, err := findCLI()
	if err != nil {
		return tokens.Token{}, err
	}
	cmd := exec.CommandContext(ctx, az, "account", "get-access-token", "--output", "json", "--resource", audience)
	// It looks for settings from the directory on that it runs in, and that of
	// tfbraid can be one of the change. Extensions of az are code that it would
	// load for this as well, so it is told of places that have none. These
	// variables go before its settings.
	cmd.Dir = filepath.Dir(az)
	cmd.Env = append(os.Environ(), "AZURE_EXTENSION_DIR="+os.DevNull, "AZURE_EXTENSION_SYS_DIR="+os.DevNull, "AZURE_EXTENSION_DEV_SOURCES=")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return tokens.Token{}, forGood(errors.New("az gave no token. Run `az login`, and see what `az account get-access-token --resource https://storage.azure.com` says"))
	}
	var given struct {
		AccessToken string `json:"accessToken"`
		End         int64  `json:"expires_on"`
	}
	if json.Unmarshal(out, &given) != nil || given.AccessToken == "" || given.End == 0 {
		return tokens.Token{}, forGood(errors.New("az gave no token that says when it ends (expires_on). A newer az does"))
	}
	return tokens.Token{Header: "Bearer " + given.AccessToken, End: time.Unix(given.End, 0)}, nil
}
