package actions

import (
	"context"
	"errors"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestBusyboxHold(t *testing.T) {
	for _, tc := range []struct {
		name, listing string
		fail          string
		want          string
	}{
		{"verified", "Package: busybox\nVersion: 1.37.0-4\nStatus: install hold installed\n", "", "ok"},
		{"not held", "Package: busybox\nStatus: install ok installed\n", "", "err"},
		{"multiple flags", "Package: busybox\nStatus: install hold,user installed\n", "", "ok"},
		{"invalid dpkg shape", "Package: busybox\nStatus: hold ok installed\n", "", "err"},
		{"missing", "", "", "err"},
		{"wrong package", "Package: busybox-extras\nStatus: install hold installed\n", "", "err"},
		{"not installed", "Package: busybox\nStatus: install hold not-installed\n", "", "err"},
		{"write failed", "", "flag", "err"},
		{"read failed", "", "status", "err"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			o := mkOpkgRunner(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				calls = append(calls, call)
				if len(args) == 0 || name != "opkg" {
					t.Fatalf("unexpected call: %s", call)
				}
				if args[0] == tc.fail {
					return nil, errors.New("failure")
				}
				if args[0] == "status" {
					return []byte(tc.listing), nil
				}
				return nil, nil
			})
			s, out := o.HoldBusybox(context.Background())
			if s != tc.want {
				t.Fatalf("status=%s output=%s", s, out)
			}
			if len(calls) == 0 || calls[0] != "opkg flag hold busybox" {
				t.Fatalf("calls=%v", calls)
			}
			if tc.fail != "flag" && (len(calls) != 2 || calls[1] != "opkg status busybox") {
				t.Fatalf("calls=%v", calls)
			}
			if _, err := os.Stat(o.LockPath); !os.IsNotExist(err) {
				t.Fatalf("lock leaked: %v", err)
			}
		})
	}
}

func TestBusyboxHoldRefusesBusyLock(t *testing.T) {
	o := mkOpkgRunner(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("executed while locked")
		return nil, nil
	})
	if err := os.WriteFile(o.LockPath, []byte("busy"), 0600); err != nil {
		t.Fatal(err)
	}
	s, _ := o.HoldBusybox(context.Background())
	if s != "locked" {
		t.Fatal(s)
	}
}

func TestBusyboxHoldUsesCronLockAndRunner(t *testing.T) {
	o := mkOpkgRunner(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "status" {
			return []byte("Package: busybox\nStatus: install hold installed\n"), nil
		}
		return nil, nil
	})
	o.SharedLockDir = filepath.Join(t.TempDir(), "cron.lock")
	if err := os.Mkdir(o.SharedLockDir, 0700); err != nil {
		t.Fatal(err)
	}
	// A fresh lock with this live process is a real cron/agent conflict.
	if err := os.WriteFile(filepath.Join(o.SharedLockDir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Opkg: o}
	res := r.Execute(context.Background(), wire.Command{ID: "hold", Action: "opkg_busybox_hold"})
	if res.Status != "locked" {
		t.Fatalf("result=%+v", res)
	}
	if err := os.RemoveAll(o.SharedLockDir); err != nil {
		t.Fatal(err)
	}
	res = r.Execute(context.Background(), wire.Command{ID: "hold2", Action: "opkg_busybox_hold"})
	if res.Status != "ok" {
		t.Fatalf("result=%+v", res)
	}
	if _, err := os.Stat(o.SharedLockDir); !os.IsNotExist(err) {
		t.Fatalf("shared lock leaked: %v", err)
	}
}

func TestUnholdBusyboxSuccessAndPartialFeed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		updateOut string
		updateErr error
		wantNote  string
	}{
		{
			name:      "all feeds ok",
			updateOut: "Updated list of available packages in /opt/var/opkg-lists/entware\n",
			wantNote:  "1.38.0-5",
		},
		{
			name:      "partial feed failure continues",
			updateOut: "Updated list of available packages in /opt/var/opkg-lists/entware\n*** Failed to download the package list from https://dead.example/Packages.gz\n",
			updateErr: errors.New("exit status 1"),
			wantNote:  "https://dead.example/Packages.gz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			statusReads := 0
			o := mkOpkgRunner(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				calls = append(calls, call)
				if name == "/opt/bin/sh" {
					return []byte("ok\n"), nil
				}
				if name == "df" && len(args) == 2 && args[0] == "-k" && args[1] == "/opt" {
					return []byte("Filesystem 1024-blocks Used Available Use% Mounted on\n/dev/sda1 100000 10000 90000 10% /opt\n"), nil
				}
				if name != "opkg" || len(args) == 0 {
					t.Fatalf("unexpected call: %s", call)
				}
				switch args[0] {
				case "flag":
					return []byte("Setting flags for package busybox to user.\n"), nil
				case "status":
					statusReads++
					if statusReads == 1 {
						return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install user installed\n"), nil
					}
					return []byte("Package: busybox\nVersion: 1.38.0-5\nStatus: install user installed\n"), nil
				case "update":
					return []byte(tc.updateOut), tc.updateErr
				case "info":
					return []byte("Package: busybox\nVersion: 1.38.0-5\nInstalled-Size: 1048576\nSize: 524288\n"), nil
				case "upgrade":
					return []byte("Upgrading busybox on root from 1.37.0-6 to 1.38.0-5...\n"), nil
				default:
					t.Fatalf("unexpected opkg args: %v", args)
					return nil, nil
				}
			})
			r := &Runner{Opkg: o}
			res := r.Execute(context.Background(), wire.Command{ID: "unhold-1", Action: "opkg_busybox_unhold"})
			if res.Status != "ok" {
				t.Fatalf("status=%s output=%s", res.Status, res.Output)
			}
			if !strings.Contains(res.Output, tc.wantNote) {
				t.Fatalf("output=%q missing %q", res.Output, tc.wantNote)
			}
			wantCalls := []string{
				"opkg flag user busybox",
				"opkg status busybox",
				"opkg update",
				"df -k /opt",
				"opkg info busybox",
				"opkg upgrade busybox",
				"opkg status busybox",
				"/opt/bin/sh -c echo ok",
			}
			if strings.Join(calls, "|") != strings.Join(wantCalls, "|") {
				t.Fatalf("calls=%v want=%v", calls, wantCalls)
			}
			if _, err := os.Stat(o.LockPath); !os.IsNotExist(err) {
				t.Fatalf("lock leaked: %v", err)
			}
		})
	}
}

func TestUnholdBusyboxErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		exec func(statusReads int, name string, args []string) ([]byte, error)
	}{
		{
			name: "flag fails",
			exec: func(_ int, _ string, args []string) ([]byte, error) {
				if args[0] == "flag" {
					return []byte("flag err"), errors.New("exit 1")
				}
				return nil, nil
			},
		},
		{
			name: "still held",
			exec: func(_ int, _ string, args []string) ([]byte, error) {
				if args[0] == "status" {
					return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install hold installed\n"), nil
				}
				return nil, nil
			},
		},
		{
			name: "update fails completely",
			exec: func(_ int, _ string, args []string) ([]byte, error) {
				switch args[0] {
				case "status":
					return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install user installed\n"), nil
				case "update":
					return []byte("*** Failed to download the package list from http://bin.entware.net/Packages.gz\n"), errors.New("exit 1")
				}
				return nil, nil
			},
		},
		{
			name: "upgrade fails",
			exec: func(_ int, name string, args []string) ([]byte, error) {
				if name == "df" {
					return []byte("Filesystem 1024-blocks Used Available Use% Mounted on\n/dev/sda1 100000 10000 90000 10% /opt\n"), nil
				}
				switch args[0] {
				case "status":
					return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install user installed\n"), nil
				case "update":
					return []byte("Updated list of available packages in /opt/var/opkg-lists/entware\n"), nil
				case "info":
					return []byte("Package: busybox\nVersion: 1.38.0-5\nInstalled-Size: 1048576\nSize: 524288\n"), nil
				case "upgrade":
					return []byte("wget failed"), errors.New("exit 1")
				}
				return nil, nil
			},
		},
		{
			name: "post status still held",
			exec: func(reads int, name string, args []string) ([]byte, error) {
				if name == "df" {
					return []byte("Filesystem 1024-blocks Used Available Use% Mounted on\n/dev/sda1 100000 10000 90000 10% /opt\n"), nil
				}
				switch args[0] {
				case "status":
					if reads == 1 {
						return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install user installed\n"), nil
					}
					return []byte("Package: busybox\nVersion: 1.37.0-6\nStatus: install hold installed\n"), nil
				case "update":
					return []byte("Updated list of available packages in /opt/var/opkg-lists/entware\n"), nil
				case "info":
					return []byte("Package: busybox\nVersion: 1.38.0-5\nInstalled-Size: 1048576\nSize: 524288\n"), nil
				}
				return nil, nil
			},
		},
		{
			name: "shell check fails",
			exec: func(_ int, name string, args []string) ([]byte, error) {
				if name == "df" {
					return []byte("Filesystem 1024-blocks Used Available Use% Mounted on\n/dev/sda1 100000 10000 90000 10% /opt\n"), nil
				}
				if name == "/opt/bin/sh" {
					return []byte("bad interpreter"), errors.New("exec error")
				}
				switch args[0] {
				case "status":
					return []byte("Package: busybox\nVersion: 1.38.0-5\nStatus: install user installed\n"), nil
				case "update":
					return []byte("Updated list of available packages in /opt/var/opkg-lists/entware\n"), nil
				case "info":
					return []byte("Package: busybox\nVersion: 1.38.0-5\nInstalled-Size: 1048576\nSize: 524288\n"), nil
				}
				return nil, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			o := mkOpkgRunner(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "opkg" && len(args) > 0 && args[0] == "status" {
					reads++
				}
				return tc.exec(reads, name, args)
			})
			s, _ := o.UnholdBusybox(context.Background())
			if s != "err" {
				t.Fatalf("got status=%s want err", s)
			}
			if _, err := os.Stat(o.LockPath); !os.IsNotExist(err) {
				t.Fatalf("lock leaked: %v", err)
			}
		})
	}
}

func TestUnholdBusyboxRefusesBusyAndCronLock(t *testing.T) {
	o := mkOpkgRunner(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("executed while locked")
		return nil, nil
	})
	if err := os.WriteFile(o.LockPath, []byte("busy"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, _ := o.UnholdBusybox(context.Background()); s != "locked" {
		t.Fatalf("got %s want locked", s)
	}
	if err := os.Remove(o.LockPath); err != nil {
		t.Fatal(err)
	}
	o.SharedLockDir = filepath.Join(t.TempDir(), "cron.lock")
	if err := os.Mkdir(o.SharedLockDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.SharedLockDir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	if s, _ := o.UnholdBusybox(context.Background()); s != "locked" {
		t.Fatalf("got %s want locked on cron lock", s)
	}
}
