package sites

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeAcceptsLoginMarker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "uid=1" {
			t.Errorf("cookie = %q", r.Header.Get("Cookie"))
		}
		_, _ = w.Write([]byte(`<html><body><a href="logout.php">退出</a></body></html>`))
	}))
	defer server.Close()
	client, err := New(Config{ID: "probe", Kind: "hhanclub", Name: "probe", BaseURL: server.URL, Cookie: "uid=1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Probe(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

func TestProbeRejectsPasswordAndChallengePages(t *testing.T) {
	for name, body := range map[string]string{
		"password":  `<html><body><input type="password" name="password"></body></html>`,
		"challenge": `<html><body><div class="cf-turnstile"></div></body></html>`,
		"anonymous": `<html><body>anonymous</body></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			client, err := New(Config{ID: "probe", Kind: "hhanclub", Name: "probe", BaseURL: server.URL, Cookie: "uid=1"})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Probe(context.Background(), false); err == nil {
				t.Fatal("probe accepted a logged-out page")
			}
		})
	}
}

func TestProbePublicRequiresOK(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	client, err := New(Config{ID: "probe", Kind: "hhanclub", Name: "probe", BaseURL: server.URL, Cookie: "uid=1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Probe(context.Background(), true); err == nil {
		t.Fatal("public probe accepted 403")
	}
}

func TestProbeFollowsSameOriginRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/index.php", http.StatusFound)
			return
		}
		if r.URL.Path == "/index.php" {
			_, _ = w.Write([]byte(`<html><body><a href="logout.php">退出</a></body></html>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client, err := New(Config{ID: "probe", Kind: "hhanclub", Name: "probe", BaseURL: server.URL, Cookie: "uid=1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Probe(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}
