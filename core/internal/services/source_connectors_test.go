package services

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/alpkeskin/rota/core/internal/models"
)

func TestBuildSourceURL(t *testing.T) {
	tests := []struct {
		name string
		src  models.ProxySource
		want string
	}{
		{
			name: "no params, no placeholder",
			src:  models.ProxySource{URL: "https://example.com/list.txt", Protocol: "http"},
			want: "https://example.com/list.txt",
		},
		{
			name: "path placeholder {protocol}",
			src:  models.ProxySource{URL: "https://openproxylist.xyz/{protocol}.txt", Protocol: "http"},
			want: "https://openproxylist.xyz/http.txt",
		},
		{
			name: "proxifly per-protocol path",
			src: models.ProxySource{
				URL:      "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/protocols/{protocol}/data.txt",
				Protocol: "socks5",
			},
			want: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/protocols/socks5/data.txt",
		},
		{
			name: "query params with {protocol} value (proxyscrape)",
			src: models.ProxySource{
				URL:      "https://api.proxyscrape.com/v4/free-proxy-list/get",
				Protocol: "http",
				QueryParams: map[string]string{
					"request": "getproxies", "protocol": "{protocol}", "country": "US", "limit": "1000",
				},
			},
			want: "https://api.proxyscrape.com/v4/free-proxy-list/get?country=US&limit=1000&protocol=http&request=getproxies",
		},
		{
			name: "plain query params (geonode)",
			src: models.ProxySource{
				URL:         "https://proxylist.geonode.com/api/proxy-list",
				Protocol:    "http",
				QueryParams: map[string]string{"limit": "100", "page": "1", "country": "all"},
			},
			want: "https://proxylist.geonode.com/api/proxy-list?country=all&limit=100&page=1",
		},
		{
			name: "param used in path is not re-sent as query",
			src: models.ProxySource{
				URL:         "https://example.com/{type}/list",
				Protocol:    "http",
				QueryParams: map[string]string{"type": "http", "country": "US"},
			},
			want: "https://example.com/http/list?country=US",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildSourceURL(&tt.src)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplyAuth(t *testing.T) {
	newReq := func() *http.Request {
		req, _ := http.NewRequest(http.MethodGet, "http://example.com/path", nil)
		return req
	}

	t.Run("none", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "none"}, "k"); err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("Authorization") != "" || req.Header.Get("X-API-Key") != "" {
			t.Errorf("expected no auth headers, got %+v", req.Header)
		}
	})

	t.Run("api_key default header", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "api_key"}, "sekret"); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("X-API-Key"); got != "sekret" {
			t.Errorf("X-API-Key = %q, want sekret", got)
		}
	})

	t.Run("api_key custom header", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "api_key", AuthHeader: "api-token"}, "tok"); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("api-token"); got != "tok" {
			t.Errorf("api-token = %q, want tok", got)
		}
	})

	t.Run("bearer", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "bearer"}, "abc123"); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer abc123" {
			t.Errorf("Authorization = %q, want Bearer abc123", got)
		}
	})

	t.Run("basic", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "basic", AuthUsername: "bob"}, "pw"); err != nil {
			t.Fatal(err)
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:pw"))
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
	})

	t.Run("query", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "query", AuthHeader: "key"}, "qv"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(req.URL.RawQuery, "key=qv") {
			t.Errorf("RawQuery = %q, want to contain key=qv", req.URL.RawQuery)
		}
	})

	t.Run("unknown type errors", func(t *testing.T) {
		req := newReq()
		if err := applyAuth(req, &models.ProxySource{AuthType: "wat"}, "k"); err == nil {
			t.Error("expected error for unknown auth type")
		}
	})
}

func TestParseJSONList(t *testing.T) {
	t.Run("root array of objects, numeric port", func(t *testing.T) {
		body := `[{"ip":"1.2.3.4","port":8080},{"ip":"5.6.7.8","port":1080}]`
		got, err := parseJSONList(strings.NewReader(body), models.SourceMapping{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2", len(got))
		}
		if got[0].address != "1.2.3.4:8080" {
			t.Errorf("got[0].address = %q", got[0].address)
		}
	})

	t.Run("nested items_path", func(t *testing.T) {
		body := `{"data":[{"ip":"1.2.3.4","port":"8080"}],"total":1}`
		m := models.SourceMapping{ItemsPath: "data", IP: "ip", Port: "port"}
		got, err := parseJSONList(strings.NewReader(body), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].address != "1.2.3.4:8080" {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("bare string elements", func(t *testing.T) {
		body := `["1.2.3.4:8080","5.6.7.8:1080"]`
		got, err := parseJSONList(strings.NewReader(body), models.SourceMapping{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2", len(got))
		}
	})

	t.Run("custom field names (monosans)", func(t *testing.T) {
		body := `[{"host":"1.2.3.4","port":8080,"username":"u","password":"p"}]`
		m := models.SourceMapping{IP: "host", Port: "port", User: "username", Pass: "password"}
		got, err := parseJSONList(strings.NewReader(body), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1", len(got))
		}
		if got[0].address != "1.2.3.4:8080" || deref(got[0].username) != "u" || deref(got[0].password) != "p" {
			t.Errorf("got = %+v", got[0])
		}
	})
}

func TestParseCSVList(t *testing.T) {
	t.Run("header ip,port", func(t *testing.T) {
		body := "ip,port\n1.2.3.4,8080\n5.6.7.8,1080\n"
		got, err := parseCSVList(strings.NewReader(body), models.SourceMapping{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].address != "1.2.3.4:8080" {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("custom headers with creds", func(t *testing.T) {
		body := "host,port,user,pass\n1.2.3.4,8080,bob,sec\n"
		m := models.SourceMapping{IP: "host", Port: "port", User: "user", Pass: "pass"}
		got, err := parseCSVList(strings.NewReader(body), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].address != "1.2.3.4:8080" || deref(got[0].username) != "bob" {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("row missing port is skipped", func(t *testing.T) {
		body := "ip,port\n1.2.3.4,8080\n9.9.9.9,\n"
		got, err := parseCSVList(strings.NewReader(body), models.SourceMapping{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Errorf("len = %d, want 1", len(got))
		}
	})
}

func TestListPresets(t *testing.T) {
	presets := ListPresets()
	if len(presets) == 0 {
		t.Fatal("expected at least one preset")
	}
	ids := map[string]bool{}
	for _, p := range presets {
		if p.ID == "" || p.URL == "" {
			t.Errorf("preset %q missing id or url", p.Label)
		}
		ids[p.ID] = true
	}
	for _, want := range []string{"proxyscrape-free", "geonode", "proxifly", "openproxylist"} {
		if !ids[want] {
			t.Errorf("expected preset %q to be present", want)
		}
	}
}
