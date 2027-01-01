package httpclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckAddress(t *testing.T) {
	t.Parallel()

	const (
		public = iota // always reachable
		inside        // only for a trusted host
		never         // not even for a trusted host
	)
	for address, kind := range map[string]int{
		"93.184.216.34:443":                  public,
		"8.8.8.8:443":                        public,
		"[2606:4700:4700::1111]:443":         public,
		"127.0.0.1:80":                       inside,
		"127.8.9.10:80":                      inside,
		"[::1]:80":                           inside,
		"10.1.2.3:80":                        inside,
		"172.16.0.1:80":                      inside,
		"192.168.1.1:80":                     inside,
		"100.64.0.1:80":                      inside,
		"[fd12:3456::1]:80":                  inside,
		"[::ffff:127.0.0.1]:80":              inside,
		"[::ffff:10.0.0.1]:80":               inside,
		"169.254.169.254:80":                 never,
		"169.254.1.1:80":                     never,
		"[::ffff:169.254.169.254]:80":        never,
		"[fd00:ec2::254]:80":                 never,
		"100.100.100.200:80":                 never,
		"168.63.129.16:80":                   never,
		"192.0.0.192:80":                     never,
		"[fe80::1%eth0]:80":                  never,
		"0.0.0.0:80":                         never,
		"0.1.2.3:80":                         never,
		"[::]:80":                            never,
		"224.0.0.1:80":                       never,
		"[ff02::1]:80":                       never,
		"255.255.255.255:80":                 never,
		"240.0.0.1:80":                       never,
		"198.18.0.1:80":                      never,
		"[::7f00:1]:80":                      never, // IPv4-compatible
		"[64:ff9b::a9fe:a9fe]:80":            never, // NAT64
		"[2002:a9fe:a9fe::1]:80":             never, // 6to4
		"[2001:0:4136:e378:8000:63bf::1]:80": never, // Teredo
		"not-an-address":                     never,
	} {
		assert.Equalf(t, kind == public, checkAddress(address, false) == nil, "untrusted %s", address)
		assert.Equalf(t, kind != never, checkAddress(address, true) == nil, "trusted %s", address)
	}
}

// A proxy would connect on our behalf, and the address check would only see the
// proxy.
func TestNoProxy(t *testing.T) {
	t.Parallel()

	c, err := New(Config{Name: "svc", BaseURL: "https://api.example.com"})
	require.NoError(t, err)
	tr, ok := c.http.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy)
}
