package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloud-barista/cm-grasshopper/lib/config"
	"github.com/cloud-barista/cm-grasshopper/pkg/api/rest/controller"
	"github.com/labstack/echo/v4"
)

func TestBasicAuthMiddleware(t *testing.T) {
	saved := config.CMGrasshopperConfig
	defer func() { config.CMGrasshopperConfig = saved }()

	enabled := true
	config.CMGrasshopperConfig.CMGrasshopper.API.Auth.Enabled = &enabled
	config.CMGrasshopperConfig.CMGrasshopper.API.Username = "admin"
	config.CMGrasshopperConfig.CMGrasshopper.API.Password = "s3cr3t"

	controller.SetReady(true)
	defer controller.SetReady(false)

	e := New()
	e.GET("/grasshopper/test-protected", func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	})

	// Unauthenticated request to a protected route must return 401.
	req := httptest.NewRequest(http.MethodGet, "/grasshopper/test-protected", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}

	// Readyz must remain unauthenticated and return 200 when ready.
	req = httptest.NewRequest(http.MethodGet, "/grasshopper/readyz", nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Valid Basic Auth credentials must pass middleware and return 200.
	req = httptest.NewRequest(http.MethodGet, "/grasshopper/test-protected", nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Wrong credentials must return 401.
	req = httptest.NewRequest(http.MethodGet, "/grasshopper/test-protected", nil)
	req.SetBasicAuth("admin", "wrong")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong creds status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}
