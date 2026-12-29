package selfhostedamnezia

import (
	"net/netip"
	"strings"
	"testing"
)

func TestParseServerConfig_DualStackAndEtalonFields(t *testing.T) {
	conf := `[Interface]
Address = 10.30.0.1/24, fd00:30::1/64
MTU = 1280
DisableCookies = on
RandomTrailers = on
ContentPaddingAddition = 10-100
HeaderProtectionKey = hpkey
S1 = 24
S2 = 24
S3 = 24
S4 = 24
`
	params, err := parseServerConfig(conf)
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	if params.Prefix != netip.MustParsePrefix("10.30.0.1/24") {
		t.Fatalf("Prefix = %v, want 10.30.0.1/24", params.Prefix)
	}
	if params.Fields["MTU"] != "1280" || params.Fields["DisableCookies"] != "on" {
		t.Fatalf("missing etalon fields: %+v", params.Fields)
	}
	client := buildClientConfig(Config{EndpointHost: "203.0.113.10", EndpointPort: 3478}, params, "priv", "pub", "psk", netip.MustParseAddr("10.30.0.2"))
	for _, want := range []string{"MTU = 1280", "DisableCookies = on", "RandomTrailers = on", "ContentPaddingAddition = 10-100"} {
		if !strings.Contains(client, want) {
			t.Fatalf("client config missing %q:\n%s", want, client)
		}
	}
}
