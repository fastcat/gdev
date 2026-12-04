package github

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"fastcat.org/go/gdev/addons/bootstrap"
	"fastcat.org/go/gdev/addons/bootstrap/apt"
	"fastcat.org/go/gdev/lib/shx"
)

const StepNameAuthLogin = "gh auth login"

type GHLoginOpts struct {
	// value for `--git-protocol` arg, "https" or "ssh", or empty string to omit
	// the arg.
	GitProtocol string
	// value for `--hostname` arg, or empty string to omit it
	Hostname string
	// values to pass to `--scopes`, or nil/empty to omit it
	Scopes []string
	// whether to request expiring credentials. gh may enable this even if not
	// requested, since it is slowly migrating to requiring this for all logins.
	// Similarly, setting this does not guarantee it will be used, it only
	// requests it.
	UseExpiringCreds bool
}

// if no hostname was requested, assume we're looking for github.com
func (o GHLoginOpts) effectiveHostname() string {
	if o.Hostname != "" {
		return o.Hostname
	}
	return "github.com"
}

func GHLoginStep(opts GHLoginOpts) *bootstrap.Step {
	loginCmd := []string{"gh", "auth", "login"}
	if opts.GitProtocol != "" {
		loginCmd = append(loginCmd, "--git-protocol", opts.GitProtocol)
	}
	loginCmd = append(loginCmd, "--hostname", opts.effectiveHostname())
	if len(opts.Scopes) > 0 {
		loginCmd = append(loginCmd, "--scopes", strings.Join(opts.Scopes, ","))
	}
	if opts.UseExpiringCreds {
		loginCmd = append(loginCmd, "--expiring")
	}
	return bootstrap.NewStep(
		StepNameAuthLogin,
		func(ctx *bootstrap.Context) error {
			needLogin, needConfig, err := checkLoggedIn(ctx, opts)
			if err != nil {
				return err
			}
			cmdOpts := []shx.Option{shx.PassStdio(), shx.WithCombinedError()}
			if bootstrap.Headless(ctx) {
				// force gh not to try to open a browser
				cmdOpts = append(cmdOpts, shx.WithEnv("BROWSER", "false"))
			}
			if needLogin {
				if res, err := shx.Run(ctx, loginCmd, cmdOpts...); err != nil {
					return err
				} else if err := res.Close(); err != nil {
					return err
				}
			}
			if needConfig {
				var cmds [][]string
				if opts.GitProtocol != "" {
					cmds = append(cmds, []string{"gh", "config", "set", "git_protocol", opts.GitProtocol})
				}
				if opts.UseExpiringCreds {
					// NOTE: this doesn't work (yet?) to convert an existing static
					// credential to an expiring one, even on later commands
					cmds = append(cmds, []string{"gh", "config", "set", "expiring_credentials", "enabled"})
				}
				for _, cmd := range cmds {
					if res, err := shx.Run(ctx, cmd, cmdOpts...); err != nil {
						return err
					} else if err := res.Close(); err != nil {
						return err
					}
				}
			}
			return nil
		},
		bootstrap.AfterSteps(apt.StepNameInstall),
		bootstrap.SkipIfNoLogins(),
	)
}

func checkLoggedIn(ctx context.Context, opts GHLoginOpts) (needLogin, needReconfig bool, _ error) {
	checkCmd := []string{
		"gh", "auth", "status",
		"--active",
		"--hostname", opts.effectiveHostname(),
		"--json", "hosts", "--jq", ".hosts | add",
	}

	res, err := shx.Run(ctx, checkCmd, shx.CaptureOutput())
	if err != nil {
		return false, false, err
	}
	defer res.Close() //nolint:errcheck
	// exit error means not logged in
	if res.Err() != nil {
		return false, false, nil
	}
	var auths []authEntry
	if err := json.UnmarshalRead(res.Stdout(), &auths); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			// not logged in anywhere
			return true, false, nil
		}
		return true, false, err
	}
	idx := slices.IndexFunc(auths, func(a authEntry) bool {
		// host has to match and be logged in and all the other config entries have
		// to match or be compatible
		result := a.Host == opts.effectiveHostname() &&
			a.Active &&
			a.State == "success" &&
			// requested scopes must not contain any values that are not contained in the active scopes
			!slices.ContainsFunc(opts.Scopes, func(s string) bool {
				return !slices.Contains(a.Scopes, s)
			})
		// git_protocol and expiring creds can be changed without redoing login
		if !result {
			fmt.Fprintf(os.Stderr, "bad login: %+#v\n", a)
		}
		return result
	})
	if idx < 0 {
		// no valid auth matches the settings, need to do a fresh login
		return true, false, nil
	} else if auth := auths[idx]; opts.UseExpiringCreds && !auth.Refreshable {
		// while there is a config setting that seems like it would allow switching
		// from a static to an expiring credential on the fly, it doesn't do that
		// yet, it only changes the default for new logins. So, for now, to switch
		// from a static to expiring credential we need to force a fresh login.
		return true, false, nil
	} else if opts.GitProtocol != "" && auth.GitProtocol != opts.GitProtocol {
		// logged in, but need config changed
		return false, true, nil
	}
	return false, false, nil
}

type authEntry struct {
	Active      bool             `json:"active"` // should be redundant
	GitProtocol string           `json:"gitProtocol"`
	Host        string           `json:"host"`
	Refreshable bool             `json:"refreshable"`
	Scopes      stringCommaSlice `json:"scopes"` // serialized as "a, b, c"
	State       string           `json:"state"`
	// other fields we don't care about omitted
}

type stringCommaSlice []string

func (s *stringCommaSlice) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	*s = strings.Split(str, ",")
	for i := range *s {
		(*s)[i] = strings.TrimSpace((*s)[i])
	}
	return nil
}

func (s stringCommaSlice) MarshalJSON() ([]byte, error) {
	return json.Marshal(strings.Join(s, ", "))
}
