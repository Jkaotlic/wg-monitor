package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"golang.org/x/term"
)

type awgmURLPatchOptions struct {
	URL              string
	APIKey           string
	Login            string
	Password         string
	TerminalUser     string
	TerminalPassword string
	Nickname         string
	OldURL           string
	NewURL           string
}

func actionAWGMURLPatch(args []string) error {
	opts, err := parseAWGMURLPatchArgs(args)
	if err != nil {
		return err
	}
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	if opts.APIKey == "" {
		if opts.Login != "" && opts.Password == "" && interactive {
			opts.Password = AskSecret("AWG Manager password")
		} else if opts.Login == "" && interactive {
			opts.APIKey = strings.TrimSpace(AskSecret("AWG Manager API key"))
		}
		if opts.APIKey == "" && (opts.Login == "" || opts.Password == "") {
			return fmt.Errorf("set AWGM_PATCH_API_KEY, or provide -login and AWGM_PATCH_PASSWORD")
		}
	}
	if opts.TerminalPassword == "" && interactive {
		opts.TerminalPassword = AskSecret("Entware terminal password")
	}
	if opts.TerminalPassword == "" {
		return fmt.Errorf("set AWGM_PATCH_TERMINAL_PASSWORD")
	}
	awgm := NewAWGMClient(opts.URL, opts.Login, opts.Password).WithAPIKey(opts.APIKey)
	if _, err := awgm.SystemInfo(context.Background()); err != nil {
		return fmt.Errorf("system-info: %w", err)
	}
	script := renderAWGMURLPatchScript(opts.Nickname, opts.OldURL, opts.NewURL)
	res, err := runAWGMBootstrapDirect(awgm, script, opts.TerminalUser, opts.TerminalPassword)
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Output) != "" {
		fmt.Println(strings.TrimSpace(res.Output))
	}
	return nil
}

func parseAWGMURLPatchArgs(args []string) (awgmURLPatchOptions, error) {
	fs := flag.NewFlagSet("awgm-url-patch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	opts := awgmURLPatchOptions{}
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Credentials: AWGM_PATCH_API_KEY or -login with AWGM_PATCH_PASSWORD, and AWGM_PATCH_TERMINAL_PASSWORD. Interactive terminals prompt for missing secrets.")
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.URL, "url", "", "AWG Manager base URL")
	fs.StringVar(&opts.Login, "login", "", "AWG Manager login")
	fs.StringVar(&opts.TerminalUser, "terminal-user", "root", "terminal login user")
	fs.StringVar(&opts.Nickname, "nickname", "", "expected agent nickname")
	fs.StringVar(&opts.OldURL, "old", "", "old backend URL (required)")
	fs.StringVar(&opts.NewURL, "new", "", "new backend URL (required)")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("unexpected positional arguments")
	}
	opts.APIKey = strings.TrimSpace(os.Getenv("AWGM_PATCH_API_KEY"))
	opts.Password = os.Getenv("AWGM_PATCH_PASSWORD")
	opts.TerminalPassword = os.Getenv("AWGM_PATCH_TERMINAL_PASSWORD")
	opts.Login = strings.TrimSpace(opts.Login)
	opts.Nickname = strings.TrimSpace(opts.Nickname)
	opts.URL = normalizeAWGMURL(opts.URL)
	if !isAWGMURLPatchBaseURL(opts.URL) {
		return opts, fmt.Errorf("url must be an HTTP(S) base URL without credentials, query, or fragment")
	}
	if !cliNicknameRe.MatchString(opts.Nickname) {
		return opts, fmt.Errorf("valid agent nickname is required")
	}
	opts.OldURL = strings.TrimRight(strings.TrimSpace(opts.OldURL), "/")
	opts.NewURL = strings.TrimRight(strings.TrimSpace(opts.NewURL), "/")
	if !isAWGMURLPatchBaseURL(opts.OldURL) || !isAWGMURLPatchBaseURL(opts.NewURL) {
		return opts, fmt.Errorf("old and new must be HTTP(S) base URLs without credentials, query, or fragment")
	}
	if opts.OldURL == opts.NewURL {
		return opts, fmt.Errorf("old and new backend URLs must differ")
	}
	return opts, nil
}

func isAWGMURLPatchBaseURL(raw string) bool {
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && !strings.ContainsAny(raw, "# \t\r\n\"\\")
}

func renderAWGMURLPatchScript(nickname, oldURL, newURL string) string {
	nickname = strings.TrimSpace(nickname)
	oldLit := strings.TrimRight(strings.TrimSpace(oldURL), "/")
	newLit := strings.TrimRight(strings.TrimSpace(newURL), "/")
	oldJSON, _ := json.Marshal(oldLit)
	newJSON, _ := json.Marshal(newLit)
	return "#!/bin/sh\nset -eu\n" +
		"CFG=/opt/etc/wg-monitor/config.yaml\n" +
		"INIT=/opt/etc/init.d/S99wg-monitor\n" +
		"NICK=" + shellQuote(nickname) + "\n" +
		"OLD=" + shellQuote(oldLit) + "\n" +
		"NEW=" + shellQuote(newLit) + "\n" +
		"OLD_JSON=" + shellQuote(string(oldJSON)) + "\n" +
		"NEW_JSON=" + shellQuote(string(newJSON)) + "\n" +
		"NEW_YAML=" + shellQuote(yamlScalar(newLit)) + "\n" +
		awgmURLPatchShell +
		awgmServiceStartBlock("wg-monitor url patched for "+shellQuote(nickname)) + "\n"
}

const awgmURLPatchShell = `
target_is_regular() {
  [ -d "${CFG%/*}" ] && [ ! -L "${CFG%/*}" ] && [ -f "$CFG" ] && [ ! -L "$CFG" ]
}

rewrite_config() {
  NICK="$NICK" OLD="$OLD" NEW="$NEW" OLD_JSON="$OLD_JSON" NEW_JSON="$NEW_JSON" NEW_YAML="$NEW_YAML" \
    PATCH_MODE="$1" awk '
  # Handle the block mappings and scalar forms written by agent installers.
  # A value or layout we cannot verify must never authorize the replacement.
  BEGIN { single = sprintf("%c", 39) }
  function trim(s) {
    sub(/^[ \t]+/, "", s)
    sub(/[ \t]+$/, "", s)
    return s
  }
  function unquote(s, quote) {
    quote = substr(s, 1, 1)
    if ((quote == "\"" || quote == single) && substr(s, length(s), 1) == quote)
      return substr(s, 2, length(s) - 2)
    return s
  }
  function scalar_is(s, literal, json, url, quote) {
    quote = substr(s, 1, 1)
    s = unquote(s)
    if (url) sub(/\/+$/, "", s)
    if (quote == single) gsub(single single, single, s)
    return s == literal || (quote == "\"" && json != "" && s == unquote(json))
  }
  function invalid() { failed = 1; exit 2 }
  {
    row = $0
    cr = ""
    if (sub(/\r$/, "", row)) cr = "\r"
    if (row ~ /^[ \t]*(#|$)/) { print; next }
    match(row, /^[ ]*/)
    indent = RLENGTH
    colon = index(row, ":")
    key = colon ? unquote(trim(substr(row, 1, colon - 1))) : ""
    value = colon ? substr(row, colon + 1) : ""
    if (value !~ /^([ \t]|$)/) key = ""
    if (!indent) {
      if (!colon) invalid()
      section = key == "backend" || key == "agent" ? key : ""
      child = 0
      target_field = 0
      if (section) {
        sections[section]++
        if (trim(value) !~ /^(#|$)/) invalid()
      }
    } else if (section) {
      if (!child) child = indent
      if (indent < child || (indent > child && target_field)) invalid()
      if (indent == child) {
        target_field = (section == "backend" && key == "url") || (section == "agent" && key == "nickname")
        if (target_field) {
          fields[section]++
          comment = ""
          if (match(value, /[ \t]+#/)) {
            comment = substr(value, RSTART)
            value = substr(value, 1, RSTART - 1)
          }
          value = trim(value)
          if (section == "agent") {
            if (!scalar_is(value, ENVIRON["NICK"], "", 0)) invalid()
          } else if (!scalar_is(value, ENVIRON["NEW"], ENVIRON["NEW_JSON"], 1)) {
            if (ENVIRON["PATCH_MODE"] != "patch" || !scalar_is(value, ENVIRON["OLD"], ENVIRON["OLD_JSON"], 1)) invalid()
            print substr(row, 1, colon) " " ENVIRON["NEW_YAML"] comment cr
            next
          }
        }
      }
    }
    print
  }
  END {
    if (failed || sections["backend"] != 1 || sections["agent"] != 1 || fields["backend"] != 1 || fields["agent"] != 1) exit 2
  }
  ' "$2"
}

if ! target_is_regular; then
  echo "agent config must be a regular file in its config directory" >&2
  exit 2
fi
before=$(sha256sum < "$CFG")
umask 077
tmp=$(mktemp "${CFG%/*}/.config.yaml.XXXXXXXXXX")
trap 'rm -f "$tmp"' 0
trap 'exit 1' HUP INT TERM
chmod 600 "$tmp"
if ! rewrite_config patch "$CFG" > "$tmp" || ! rewrite_config verify "$tmp" > /dev/null; then
  echo "agent.nickname or backend.url could not be verified in the config" >&2
  exit 2
fi
if ! target_is_regular || [ "$(sha256sum < "$CFG")" != "$before" ]; then
  echo "agent config changed during patch" >&2
  exit 2
fi
mv -f "$tmp" "$CFG"
`
