package wire

import "testing"

func TestSelectAWGImportBackend(t *testing.T) {
	baseConf := []byte("[Interface]\nPrivateKey = k\nJc = 4\nI1 = <b 0x11>\n")
	if got := SelectAWGImportBackend(baseConf, ""); got != "nativewg" {
		t.Fatalf("AWG 2.0 empty version: got %q, want nativewg", got)
	}
	if got := SelectAWGImportBackend(baseConf, "2.0"); got != "nativewg" {
		t.Fatalf("AWG 2.0 version: got %q, want nativewg", got)
	}
	for _, ver := range []string{"awg3", "awg3.0", "3.0", "3.1", " 3 "} {
		if got := SelectAWGImportBackend(baseConf, ver); got != "kernel" {
			t.Fatalf("version %q: got %q, want kernel", ver, got)
		}
	}
	for _, line := range []string{
		"HeaderProtectionKey = hpkey",
		"randomtrailers = 16-32",
		"ContentPaddingAddition = 64",
		"DisableCookies = on",
	} {
		conf := append([]byte{}, baseConf...)
		conf = append(conf, []byte(line+"\n")...)
		if got := SelectAWGImportBackend(conf, "2.0"); got != "kernel" {
			t.Fatalf("%q: got %q, want kernel", line, got)
		}
	}
}
