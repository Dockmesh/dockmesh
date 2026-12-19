package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/proxyimage"
	"github.com/dockmesh/dockmesh/internal/settings"
)

const channelImage = "docker.io/library/caddy:2.11.9@sha256:9999999999999999999999999999999999999999999999999999999999999999"

func proxyImagesEnv(t *testing.T, stored map[string]string) *authzEnv {
	t.Helper()
	e := newAuthzEnv(t)
	e.h.Settings = settings.NewStore(e.db)
	for k, v := range stored {
		if err := e.h.Settings.Set(context.Background(), k, v); err != nil {
			t.Fatal(err)
		}
	}
	e.h.Proxy = proxy.NewService(e.db, nil, false)
	e.h.Proxy.SetSettings(e.h.Settings)
	v, err := proxyimage.DefaultVerifier()
	if err != nil {
		t.Fatal(err)
	}
	e.h.ProxyImages = proxyimage.New(e.h.Proxy, e.h.Settings, v)
	return e
}

func decodeStatus(t *testing.T, body []byte) proxyimage.Status {
	t.Helper()
	var st proxyimage.Status
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestProxyImageUpdateEndpoints(t *testing.T) {
	e := proxyImagesEnv(t, nil)

	rr := httptest.NewRecorder()
	e.h.GetProxyImageUpdates(rr, httptest.NewRequest(http.MethodGet, "/proxy/image-updates", nil))
	st := decodeStatus(t, rr.Body.Bytes())
	if rr.Code != http.StatusOK || st.Mode != proxyimage.ModeAutomatic || !st.Managed || st.Track != proxyimage.CaddyTrack || st.Current.Version != "2.11.7" {
		t.Fatalf("status %d %+v", rr.Code, st)
	}

	rr = post(t, e.h.SetProxyImageUpdateMode, "/proxy/image-updates", "127.0.0.1:1", map[string]string{"mode": "weekly"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown mode: %d", rr.Code)
	}
	rr = post(t, e.h.SetProxyImageUpdateMode, "/proxy/image-updates", "127.0.0.1:1", map[string]string{"mode": "notify"})
	if rr.Code != http.StatusOK || decodeStatus(t, rr.Body.Bytes()).Mode != proxyimage.ModeNotify {
		t.Fatalf("set notify: %d %s", rr.Code, rr.Body)
	}

	rr = post(t, e.h.ApplyProxyImageUpdate, "/proxy/image-updates/apply", "127.0.0.1:1", map[string]string{"digest": "latest"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("apply without digest: %d", rr.Code)
	}
	rr = post(t, e.h.ApplyProxyImageUpdate, "/proxy/image-updates/apply", "127.0.0.1:1", map[string]string{"digest": "sha256:" + strings.Repeat("9", 64)})
	if rr.Code != http.StatusConflict {
		t.Fatalf("apply without a manifest: %d %s", rr.Code, rr.Body)
	}

	if err := e.h.Settings.Set(context.Background(), proxy.KeyImageState, `{"serial":1}`); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	e.h.ListSettings(rr, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if strings.Contains(rr.Body.String(), proxy.KeyImageState) {
		t.Fatalf("GET /settings lists the updater state: %s", rr.Body)
	}

	// The state the updater keeps can't be written through the generic
	// settings API.
	for _, key := range []string{proxy.KeyImageState, proxy.KeyImageUpdates, proxy.KeyCaddyImage, proxy.KeyCaddyImagePrevious} {
		rr = post(t, e.h.UpdateSettings, "/settings", "127.0.0.1:1", []map[string]string{{"key": key, "value": "x"}})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("generic write of %s: %d", key, rr.Code)
		}
	}
}

// Choosing a version by hand pins image updates, so the next check
// doesn't replace it.
func TestManualVersionSwitchPinsImageUpdates(t *testing.T) {
	e := proxyImagesEnv(t, nil)
	rr := post(t, e.h.SetProxyVersion, "/proxy/version", "127.0.0.1:1", map[string]string{"version": proxy.TestedVersions[0].Version})
	if rr.Code != http.StatusOK {
		t.Fatalf("switch: %d %s", rr.Code, rr.Body)
	}
	if m := e.h.ProxyImages.Mode(); m != proxyimage.ModePinned {
		t.Fatalf("mode = %s", m)
	}
}

// Rolling back from an image an update installed keeps that digest from
// coming back.
func TestManualRollbackSkipsChannelImage(t *testing.T) {
	e := proxyImagesEnv(t, map[string]string{proxy.KeyCaddyImage: channelImage, proxy.KeyCaddyPrevious: "2.11.7"})
	if img, _ := e.h.Proxy.CurrentImage(); img != channelImage {
		t.Fatalf("image = %s", img)
	}
	rr := post(t, e.h.RollbackProxyVersion, "/proxy/version/rollback", "127.0.0.1:1", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rr.Code, rr.Body)
	}
	st := e.h.ProxyImages.Status()
	if len(st.Skipped) != 1 || st.Skipped[0].Digest != "sha256:"+strings.Repeat("9", 64) || st.Skipped[0].Version != "2.11.9" {
		t.Fatalf("skipped = %+v", st.Skipped)
	}
	if st.Current.Version != "2.11.7" {
		t.Fatalf("current = %+v", st.Current)
	}
}
