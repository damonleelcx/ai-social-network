package edition

import (
	"net/http/httptest"
	"testing"
)

func TestFromRequest(t *testing.T) {
	cases := []struct {
		name, url string
		hdr       map[string]string
		want      Edition
	}{
		{"nothing said", "/", nil, Global},
		{"the app's header", "/", map[string]string{Header: "global"}, Global},
		{"the mini program's header", "/", map[string]string{Header: "China"}, China},
		{"a link's parameter", "/legal/terms?edition=china", nil, China},
		{"the header beats the parameter", "/?edition=china", map[string]string{Header: "global"}, Global},
		{"an old mini program, by WeChat's own referer", "/", map[string]string{"Referer": "https://servicewechat.com/wx1/3/page-frame.html"}, China},
		{"a look-alike referer", "/", map[string]string{"Referer": "https://servicewechat.com.evil.example/"}, Global},
		{"WeChat's browser", "/", map[string]string{"User-Agent": "Mozilla/5.0 MicroMessenger/8.0"}, China},
		{"WeChat's browser asking for global", "/", map[string]string{"User-Agent": "MicroMessenger/8.0", Header: "global"}, Global},
		{"nonsense", "/?edition=admin", map[string]string{Header: "root"}, Global},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.url, nil)
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		if got := FromRequest(r); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestStored(t *testing.T) {
	defer func() { AccountDefault = Global }()
	g, c, bad := "global", "china", "x"
	AccountDefault = China
	if Stored(nil) != China || Stored(&g) != Global || Stored(&c) != China || Stored(&bad) != China {
		t.Fatal("stored editions on the China copy")
	}
}
