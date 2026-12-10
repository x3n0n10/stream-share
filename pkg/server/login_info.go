package server

import (
	"strconv"
	"time"
)

const loginMessage = "This connection is offered to you by StreamShare."

// loginUserInfo builds the player login user_info from the cached provider
// account info (never fetching); stand-ins are used while the cache is empty.
func (c *Config) loginUserInfo(now time.Time) map[string]interface{} {
	unix := func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
	ui := map[string]interface{}{
		"username":               c.User.String(),
		"password":               c.Password.String(),
		"message":                loginMessage,
		"auth":                   "1",
		"status":                 "Active",
		"exp_date":               unix(now.Add(365 * 24 * time.Hour)),
		"is_trial":               "0",
		"active_cons":            "0",
		"created_at":             unix(now),
		"max_connections":        "1",
		"allowed_output_formats": []string{"m3u8", "ts"},
	}
	info := c.providerAccountCached().Info
	if info == nil {
		return ui
	}
	ui["status"] = info.Status
	if info.IsTrial {
		ui["is_trial"] = "1"
	}
	ui["exp_date"] = nil
	if info.ExpiresAt != nil {
		ui["exp_date"] = unix(*info.ExpiresAt)
	}
	if info.CreatedAt != nil {
		ui["created_at"] = unix(*info.CreatedAt)
	}
	if c.PassThrough && info.MaxConnections > 0 {
		ui["max_connections"] = strconv.Itoa(info.MaxConnections)
	}
	return ui
}
