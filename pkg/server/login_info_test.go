package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	xtreamapi "github.com/lucasduport/stream-share/pkg/xtream"
)

func loginTestInfo() *xtreamapi.AccountInfo {
	return &xtreamapi.AccountInfo{
		Status: "Expired", IsTrial: true,
		ExpiresAt:      timePtr(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)),
		CreatedAt:      timePtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
		MaxConnections: 2, ActiveConnections: 5, Message: "provider text",
	}
}

func unixStr(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func TestLoginUserInfoFromProvider(t *testing.T) {
	info := loginTestInfo()
	ui := providerConfigWith(info).loginUserInfo(time.Now())
	want := map[string]interface{}{
		"status": "Expired", "is_trial": "1", "exp_date": unixStr(*info.ExpiresAt),
		"created_at": unixStr(*info.CreatedAt), "max_connections": "1",
		"active_cons": "0", "auth": "1", "message": loginMessage,
	}
	for k, v := range want {
		if ui[k] != v {
			t.Errorf("%s = %v, want %v", k, ui[k], v)
		}
	}
}

func TestLoginUserInfoPassThroughLimit(t *testing.T) {
	c := providerConfigWith(loginTestInfo())
	c.PassThrough = true
	if got := c.loginUserInfo(time.Now())["max_connections"]; got != "2" {
		t.Errorf("max_connections = %v, want 2", got)
	}
}

func TestLoginUserInfoUnreportedLimit(t *testing.T) {
	info := loginTestInfo()
	info.MaxConnections = 0
	c := providerConfigWith(info)
	c.PassThrough = true
	if got := c.loginUserInfo(time.Now())["max_connections"]; got != "1" {
		t.Errorf("max_connections = %v, want 1", got)
	}
}

func TestLoginUserInfoNoExpiry(t *testing.T) {
	info := loginTestInfo()
	info.ExpiresAt = nil
	ui := providerConfigWith(info).loginUserInfo(time.Now())
	v, ok := ui["exp_date"]
	if !ok || v != nil {
		t.Errorf("exp_date = %v (present %v), want present nil", v, ok)
	}
}

func TestLoginUserInfoEmptyCache(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("login must not contact the provider")
	}))
	defer provider.Close()
	c := providerConfigWith(nil)
	c.XtreamBaseURL = provider.URL
	c.providerInfo = &providerInfoState{}
	c.PassThrough = true
	now := time.Now()
	ui := c.loginUserInfo(now)
	if ui["status"] != "Active" || ui["max_connections"] != "1" ||
		ui["exp_date"] != unixStr(now.Add(365*24*time.Hour)) {
		t.Errorf("unexpected stand-ins: %v", ui)
	}
}

func TestPlayerAPILoginUsesUserInfo(t *testing.T) {
	c := providerConfigWith(loginTestInfo())
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/player_api.php", nil)
	ctx.Request.Host = "example.com:8080"
	c.xtreamPlayerAPI(ctx, url.Values{})

	var resp struct {
		UserInfo   map[string]interface{} `json:"user_info"`
		ServerInfo map[string]interface{} `json:"server_info"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.UserInfo["message"] != loginMessage {
		t.Errorf("message = %v", resp.UserInfo["message"])
	}
	if resp.ServerInfo["timezone"] != "UTC" {
		t.Errorf("timezone = %v", resp.ServerInfo["timezone"])
	}
}
