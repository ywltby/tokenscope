package netproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPACRoutesByDestination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		fmt.Fprint(w, `function FindProxyForURL(url,host){ if(host=="models.dev"){return "PROXY 127.0.0.1:8991";}return "DIRECT";}`)
	}))
	defer srv.Close()
	u, err := windows.UTF16PtrFromString(srv.URL + "/proxy.pac")
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"models.dev", "openrouter.ai"} {
		target, _ := url.Parse("https://" + host + "/catalog")
		result, err := automaticProxy(target, userConfig{script: u})
		if err != nil {
			t.Fatal(err)
		}
		if host == "models.dev" && (result == nil || result.Host != "127.0.0.1:8991") {
			t.Fatal("missing PAC route", result)
		}
		if host == "openrouter.ai" && result != nil {
			t.Fatal("missing direct PAC route", result)
		}
	}
}
