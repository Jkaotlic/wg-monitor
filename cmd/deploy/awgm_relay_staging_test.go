package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestTemporaryAWGMRelayUsesPrivateStaging(t *testing.T) {
	const stage = "/tmp/wg-monitor-awgm.Xy12345678"
	for _, mode := range []string{"bootstrap", "system_info"} {
		t.Run(mode, func(t *testing.T) {
			remote := newFakeRemote()
			remote.reply = func(command string) (string, string, int, error) {
				if strings.Contains(command, "mktemp -d") {
					return stage + "\n", "", 0, nil
				}
				return "", "", 0, nil
			}
			_, _, _, err := runTemporaryAWGMRelay(remote, awgmRelayConfig{Mode: mode})
			if err != nil {
				t.Fatal(err)
			}
			calls := []string{
				"run: umask 077; mktemp -d /tmp/wg-monitor-awgm.XXXXXXXXXX",
				"upload: " + stage + "/relay.py mode=600",
				"upload: " + stage + "/config.json mode=600",
				"run: /usr/bin/python3 -I '" + stage + "/relay.py' '" + stage + "/config.json'",
				"run: rm -f -- '" + stage + "/relay.py' '" + stage + "/config.json' && rmdir -- '" + stage + "'",
			}
			if strings.Join(remote.calls, "\n") != strings.Join(calls, "\n") {
				t.Fatalf("unexpected relay stages: %v", remote.calls)
			}
			var cfg awgmRelayConfig
			if err := json.Unmarshal(remote.uploads[stage+"/config.json"], &cfg); err != nil || cfg.Mode != mode {
				t.Fatalf("uploaded config mode=%q: %v", cfg.Mode, err)
			}
		})
	}
}

func TestTemporaryAWGMRelayRejectsUnexpectedStaging(t *testing.T) {
	remote := newFakeRemote()
	remote.reply = func(string) (string, string, int, error) {
		return "/tmp/other-directory\n", "", 0, nil
	}
	if _, _, _, err := runTemporaryAWGMRelay(remote, awgmRelayConfig{}); err == nil {
		t.Fatal("expected invalid staging path to be rejected")
	}
	if len(remote.calls) != 1 || len(remote.uploads) != 0 {
		t.Fatalf("staging path was used after validation failed: %v", remote.calls)
	}
}

func TestTemporaryAWGMRelayCleansUpAfterUploadFailure(t *testing.T) {
	remote := &failingAWGMRelayUpload{newFakeRemote()}
	remote.reply = func(command string) (string, string, int, error) {
		if strings.Contains(command, "mktemp") {
			return "/tmp/wg-monitor-awgm.Xy12345678\n", "", 0, nil
		}
		return "", "", 0, nil
	}
	if _, _, _, err := runTemporaryAWGMRelay(remote, awgmRelayConfig{}); err == nil {
		t.Fatal("expected upload error")
	}
	if remote.indexOfCall("rmdir -- ") < 0 || remote.indexOfCall("/usr/bin/python3") >= 0 {
		t.Fatalf("expected cleanup without starting relay: %v", remote.calls)
	}
}

type failingAWGMRelayUpload struct{ *fakeRemote }

func (r *failingAWGMRelayUpload) UploadSFTPMode(path string, data []byte, mode string) error {
	if strings.HasSuffix(path, "/config.json") {
		return errors.New("fixture upload failure")
	}
	return r.fakeRemote.UploadSFTPMode(path, data, mode)
}
