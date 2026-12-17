package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agentflow/internal/auth"
	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestNormalizeChineseName(t *testing.T) {
	valid := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "spaces only", raw: "   ", want: ""},
		{name: "trim", raw: "  张三  ", want: "张三"},
		{name: "common symbols", raw: "阿卜杜·热合曼", want: "阿卜杜·热合曼"},
		{name: "latin digits hyphen space", raw: "Alice-01 张", want: "Alice-01 张"},
		{name: "32 han", raw: strings.Repeat("张", 32), want: strings.Repeat("张", 32)},
		{name: "32 emoji", raw: strings.Repeat("😀", 32), want: strings.Repeat("😀", 32)},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeChineseName(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("normalizeChineseName(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{name: "33 han", raw: strings.Repeat("张", 33)},
		{name: "33 emoji", raw: strings.Repeat("😀", 33)},
		{name: "newline", raw: "张\n三"},
		{name: "carriage return", raw: "张\r三"},
		{name: "tab", raw: "张\t三"},
		{name: "nul control", raw: "张\x00三"},
		{name: "del control", raw: "张\x7f三"},
		{name: "line separator", raw: "张\u2028三"},
		{name: "paragraph separator", raw: "张\u2029三"},
		{name: "mixed unicode too long", raw: strings.Repeat("a", 32) + "张"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeChineseName(tc.raw)
			if err == nil {
				t.Fatalf("normalizeChineseName(%q) = %q, want error", tc.raw, got)
			}
			for _, needle := range []string{"中文名", "1–32"} {
				if !strings.Contains(err.Error(), needle) {
					t.Fatalf("error %q must contain %q", err.Error(), needle)
				}
			}
		})
	}
}

var profileTestRequests atomic.Int32

func profileRequest(h http.Handler, method, path string, cookie *http.Cookie, origin, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, bytes.NewBufferString(body))
	r.Header.Set("Content-Type", "application/json")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	r.RemoteAddr = fmt.Sprintf("192.0.2.%d:4321", profileTestRequests.Add(1)%250+1)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func jsonBody(t *testing.T, value map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRegisterChineseName(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	t.Setenv("AGENTFLOW_SCHEDULER_ENABLED", "false")
	t.Setenv("AGENTFLOW_TRUST_IDENTITY_HEADERS", "false")
	t.Setenv("AGENTFLOW_SSO_APP_TOKEN", "")
	t.Setenv("AGENTFLOW_SSO_LOGIN_URL", "")
	t.Setenv("AGENTFLOW_PLATFORM_ADMINS", "")
	t.Setenv("AGENTFLOW_ALLOW_SIGNUP", "true")
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	h := New(s, engine.New(s, runtime.NewManager(t.TempDir())), nil, "", "")

	register := func(body map[string]any) (*httptest.ResponseRecorder, auth.User, bool) {
		w := profileRequest(h, "POST", "/api/auth/register", nil, "http://localhost", jsonBody(t, body))
		var payload struct {
			User  auth.User `json:"user"`
			Admin bool      `json:"admin"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &payload)
		return w, payload.User, payload.Admin
	}

	t.Run("first account with chinese name becomes admin", func(t *testing.T) {
		w, user, admin := register(map[string]any{
			"login": "cn_reg_first", "password": "first-pass", "chineseName": "  测试用户甲  ",
		})
		if w.Code != 200 || user.LoginName != "cn_reg_first" || user.ChineseName != "测试用户甲" || !admin {
			t.Fatalf("register = %d %s", w.Code, w.Body.String())
		}
		stored, ok := s.UserByLoginName("cn_reg_first")
		if !ok || stored.ChineseName != "测试用户甲" || !domain.IsPlatformAdmin(stored) {
			t.Fatalf("stored = %+v ok=%v", stored, ok)
		}
	})

	t.Run("missing or blank chinese name falls back to login", func(t *testing.T) {
		for _, tc := range []struct {
			login string
			body  map[string]any
		}{
			{login: "cn_reg_empty", body: map[string]any{"login": "cn_reg_empty", "password": "empty-pass"}},
			{login: "cn_reg_space", body: map[string]any{"login": "cn_reg_space", "password": "space-pass", "chineseName": "   "}},
		} {
			w, user, admin := register(tc.body)
			if w.Code != 200 || user.ChineseName != tc.login || admin {
				t.Fatalf("%s register = %d %s", tc.login, w.Code, w.Body.String())
			}
			stored, ok := s.UserByLoginName(tc.login)
			if !ok || stored.ChineseName != tc.login {
				t.Fatalf("%s stored = %+v ok=%v", tc.login, stored, ok)
			}
		}
	})

	t.Run("common name symbols and 32 characters accepted", func(t *testing.T) {
		limit := strings.Repeat("张", 32)
		for _, tc := range []struct {
			login string
			name  string
		}{
			{login: "cn_reg_sym1", name: "阿卜杜·热合曼"},
			{login: "cn_reg_sym2", name: "Alice-01 张"},
			{login: "cn_reg_32", name: limit},
		} {
			w, user, _ := register(map[string]any{"login": tc.login, "password": "name-pass", "chineseName": tc.name})
			if w.Code != 200 || user.ChineseName != tc.name {
				t.Fatalf("%s register = %d %s", tc.login, w.Code, w.Body.String())
			}
			stored, ok := s.UserByLoginName(tc.login)
			if !ok || stored.ChineseName != tc.name {
				t.Fatalf("%s stored = %+v ok=%v", tc.login, stored, ok)
			}
		}
	})

	t.Run("invalid chinese name rejected without creating account", func(t *testing.T) {
		for _, tc := range []struct {
			login string
			name  string
		}{
			{login: "cn_reg_bad33", name: strings.Repeat("张", 33)},
			{login: "cn_reg_nl", name: "张\n三"},
			{login: "cn_reg_cr", name: "张\r三"},
			{login: "cn_reg_tab", name: "张\t三"},
			{login: "cn_reg_ls", name: "张\u2028三"},
			{login: "cn_reg_ps", name: "张\u2029三"},
		} {
			w, _, _ := register(map[string]any{"login": tc.login, "password": "bad-name-pass", "chineseName": tc.name})
			if w.Code != 400 {
				t.Fatalf("%s register = %d %s", tc.login, w.Code, w.Body.String())
			}
			var payload struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			for _, needle := range []string{"中文名", "1–32"} {
				if !strings.Contains(payload.Error, needle) {
					t.Fatalf("%s error %q must contain %q", tc.login, payload.Error, needle)
				}
			}
			if _, ok := s.UserByLoginName(tc.login); ok {
				t.Fatalf("%s must not be created", tc.login)
			}
		}
	})

	t.Run("invalid password still rejected before chinese name", func(t *testing.T) {
		w, _, _ := register(map[string]any{"login": "cn_reg_badpass", "password": "123", "chineseName": "张三"})
		if w.Code != 400 {
			t.Fatalf("register = %d %s", w.Code, w.Body.String())
		}
		if _, ok := s.UserByLoginName("cn_reg_badpass"); ok {
			t.Fatal("account created with short password")
		}
	})

	t.Run("legacy signup body without chineseName still works", func(t *testing.T) {
		w := profileRequest(h, "POST", "/api/auth/register", nil, "http://localhost", jsonBody(t, map[string]any{"login": "cn_reg_legacy", "password": "legacy-pass"}))
		if w.Code != 200 {
			t.Fatalf("legacy register = %d %s", w.Code, w.Body.String())
		}
		stored, ok := s.UserByLoginName("cn_reg_legacy")
		if !ok || stored.ChineseName != "cn_reg_legacy" {
			t.Fatalf("legacy stored = %+v ok=%v", stored, ok)
		}
	})
}

func TestLocalProfileUpdate(t *testing.T) {
	s, client, owner, member := platformSettingsFixture(t)
	// 请求未登录时应由本人校验返回 403，而不是先被全局中间件拦住。
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "false")
	ownerUser, _ := s.UserByLoginName("owner")

	// 先写入 StaffID/部门/角色，确认局部更新不会覆盖这些字段。
	if err := s.PutUser(domain.User{
		ID: ownerUser.ID, LoginName: "owner", ChineseName: "旧中文名",
		StaffID: 42, DeptID: 7, DeptName: "平台部", PlatformRole: domain.PlatformRoleAdmin,
	}); err != nil {
		t.Fatal(err)
	}
	ownerPath := fmt.Sprintf("/api/users/%d/profile", ownerUser.ID)
	const origin = "http://localhost"

	checkOwnerUnchanged := func(t *testing.T, want string) {
		t.Helper()
		stored, ok := s.User(ownerUser.ID)
		if !ok || stored.ChineseName != want || stored.StaffID != 42 || stored.DeptID != 7 || stored.DeptName != "平台部" || !domain.IsPlatformAdmin(stored) {
			t.Fatalf("owner row changed unexpectedly: %+v", stored)
		}
	}

	t.Run("update own chinese name and keep other profile fields", func(t *testing.T) {
		w := client.call(owner, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": "  项目负责人  "}))
		if w.Code != 200 {
			t.Fatalf("update = %d %s", w.Code, w.Body.String())
		}
		var updated domain.User
		if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.ID != ownerUser.ID || updated.LoginName != "owner" || updated.ChineseName != "项目负责人" ||
			updated.StaffID != 42 || updated.DeptID != 7 || updated.DeptName != "平台部" || updated.PlatformRole != domain.PlatformRoleAdmin {
			t.Fatalf("updated = %+v", updated)
		}
		checkOwnerUnchanged(t, "项目负责人")
		if !s.CheckLocalPassword(ownerUser.ID, "owner-password") {
			t.Fatal("local password must survive profile update")
		}
	})

	t.Run("clear falls back to login name", func(t *testing.T) {
		w := client.call(owner, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": "   "}))
		if w.Code != 200 {
			t.Fatalf("clear = %d %s", w.Code, w.Body.String())
		}
		var updated domain.User
		if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.ChineseName != "owner" {
			t.Fatalf("cleared chineseName = %q, want owner", updated.ChineseName)
		}
		checkOwnerUnchanged(t, "owner")
	})

	t.Run("invalid chinese names rejected and db unchanged", func(t *testing.T) {
		if w := client.call(owner, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": "保持名称"})); w.Code != 200 {
			t.Fatalf("seed chinese name = %d %s", w.Code, w.Body.String())
		}
		for _, name := range []string{strings.Repeat("张", 33), "张\n三", "张\t三", "张\u2028三", "张\u2029三"} {
			w := client.call(owner, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": name}))
			if w.Code != 400 || !strings.Contains(w.Body.String(), "中文名") || !strings.Contains(w.Body.String(), "1–32") {
				t.Fatalf("invalid %q = %d %s", name, w.Code, w.Body.String())
			}
			checkOwnerUnchanged(t, "保持名称")
		}
	})

	t.Run("malformed or unknown or missing fields rejected", func(t *testing.T) {
		for _, body := range []string{
			`{}`,
			`{"chineseName":null}`,
			`{"chineseName":123}`,
			`{"chineseName":"张三","extra":true}`,
			`{`,
			`[]`,
			`{"chineseName":"张三"}{"chineseName":"李四"}`,
		} {
			w := client.call(owner, "PUT", ownerPath, origin, body)
			if w.Code != 400 {
				t.Fatalf("body %s = %d %s", body, w.Code, w.Body.String())
			}
			checkOwnerUnchanged(t, "保持名称")
		}
	})

	t.Run("other user forbidden", func(t *testing.T) {
		w := client.call(member, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": "越权改名"}))
		if w.Code != 403 {
			t.Fatalf("other user = %d %s", w.Code, w.Body.String())
		}
		checkOwnerUnchanged(t, "保持名称")
	})

	t.Run("unauthenticated forbidden", func(t *testing.T) {
		w := client.call(nil, "PUT", ownerPath, origin, jsonBody(t, map[string]any{"chineseName": "未登录改名"}))
		if w.Code != 403 {
			t.Fatalf("unauthenticated = %d %s", w.Code, w.Body.String())
		}
		checkOwnerUnchanged(t, "保持名称")
	})

	t.Run("cross origin and missing origin forbidden", func(t *testing.T) {
		for _, badOrigin := range []string{"https://attacker.invalid", ""} {
			w := client.call(owner, "PUT", ownerPath, badOrigin, jsonBody(t, map[string]any{"chineseName": "跨源改名"}))
			if w.Code != 403 {
				t.Fatalf("origin %q = %d %s", badOrigin, w.Code, w.Body.String())
			}
			checkOwnerUnchanged(t, "保持名称")
		}
	})

	t.Run("invalid id rejected", func(t *testing.T) {
		for _, path := range []string{"/api/users/abc/profile", "/api/users/0/profile", "/api/users/-1/profile"} {
			w := client.call(owner, "PUT", path, origin, jsonBody(t, map[string]any{"chineseName": "张三"}))
			if w.Code != 400 {
				t.Fatalf("id path %s = %d %s", path, w.Code, w.Body.String())
			}
		}
	})

	t.Run("wrong method stays 405 json", func(t *testing.T) {
		w := client.call(owner, "GET", ownerPath, "", "")
		if w.Code != 405 || !strings.Contains(w.Body.String(), "method not allowed") {
			t.Fatalf("GET profile = %d %s", w.Code, w.Body.String())
		}
		w = client.call(owner, "POST", ownerPath, origin, `{}`)
		if w.Code != 405 || !strings.Contains(w.Body.String(), "method not allowed") {
			t.Fatalf("POST profile = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("existing credentials route still guarded", func(t *testing.T) {
		w := client.call(member, "PUT", fmt.Sprintf("/api/users/%d/credentials", ownerUser.ID), origin, `{}`)
		if w.Code != 403 {
			t.Fatalf("other credentials = %d %s", w.Code, w.Body.String())
		}
		w = client.call(owner, "GET", fmt.Sprintf("/api/users/%d/credentials", ownerUser.ID), "", "")
		if w.Code != 405 {
			t.Fatalf("GET credentials = %d %s", w.Code, w.Body.String())
		}
	})
}

func TestPlatformAccountProfileUpdate(t *testing.T) {
	s, client, owner, member := platformSettingsFixture(t)
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "false")
	const origin = "http://localhost"

	alice, err := s.CreateLocalAccount("alice", "alice-pass", false)
	if err != nil {
		t.Fatal(err)
	}
	ghost, err := s.CreateLocalAccount("ghost", "ghost-pass", false)
	if err != nil {
		t.Fatal(err)
	}
	// 把 ghost 变成无本地密码账号（模拟 GitHub/网关账号）。
	if err := s.DB.Exec("DELETE FROM local_accounts WHERE user_id = ?", ghost.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !s.CheckLocalPassword(alice.ID, "alice-pass") {
		t.Fatal("seed alice password missing")
	}

	alicePath := fmt.Sprintf("/api/platform/accounts/%d/profile", alice.ID)
	ghostPath := fmt.Sprintf("/api/platform/accounts/%d/profile", ghost.ID)

	passwordHash := func(userID int64) string {
		var hash string
		if err := s.DB.Raw("SELECT password_hash FROM local_accounts WHERE user_id = ?", userID).Scan(&hash).Error; err != nil {
			t.Fatal(err)
		}
		return hash
	}

	loginAttempt := func(login, password string) *httptest.ResponseRecorder {
		return profileRequest(client.h, "POST", "/api/auth/password", nil, origin, jsonBody(t, map[string]any{"login": login, "password": password}))
	}

	t.Run("rename only keeps password hash and allows old password", func(t *testing.T) {
		beforeHash := passwordHash(alice.ID)
		w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "  爱丽丝  "}))
		if w.Code != 200 {
			t.Fatalf("rename = %d %s", w.Code, w.Body.String())
		}
		var account repo.PlatformAccount
		if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil {
			t.Fatal(err)
		}
		if account.UserID != alice.ID || account.LoginName != "alice" || account.ChineseName != "爱丽丝" || !account.Password || account.Admin || account.Disabled || account.CodeBuddyAPIKey {
			t.Fatalf("account = %+v", account)
		}
		stored, _ := s.User(alice.ID)
		if stored.ChineseName != "爱丽丝" {
			t.Fatalf("stored chinese name = %q", stored.ChineseName)
		}
		if afterHash := passwordHash(alice.ID); afterHash != beforeHash {
			t.Fatal("password hash must stay unchanged when new password is omitted")
		}
		if w := loginAttempt("alice", "alice-pass"); w.Code != 200 {
			t.Fatalf("old password login = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("rename and reset password together", func(t *testing.T) {
		beforeHash := passwordHash(alice.ID)
		w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "爱丽丝新", "password": "alice-second-pass"}))
		if w.Code != 200 {
			t.Fatalf("rename+reset = %d %s", w.Code, w.Body.String())
		}
		var account repo.PlatformAccount
		if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil {
			t.Fatal(err)
		}
		if account.LoginName != "alice" || account.ChineseName != "爱丽丝新" || !account.Password {
			t.Fatalf("account = %+v", account)
		}
		stored, _ := s.User(alice.ID)
		if stored.ChineseName != "爱丽丝新" {
			t.Fatalf("stored chinese name = %q", stored.ChineseName)
		}
		if afterHash := passwordHash(alice.ID); afterHash == beforeHash {
			t.Fatal("password hash should change when new password is provided")
		}
		if s.CheckLocalPassword(alice.ID, "alice-pass") {
			t.Fatal("old password should stop working")
		}
		if !s.CheckLocalPassword(alice.ID, "alice-second-pass") {
			t.Fatal("new password should work")
		}
		if w := loginAttempt("alice", "alice-second-pass"); w.Code != 200 {
			t.Fatalf("new password login = %d %s", w.Code, w.Body.String())
		}
		if w := loginAttempt("alice", "alice-pass"); w.Code != 401 {
			t.Fatalf("old password login = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("short password rejects whole update", func(t *testing.T) {
		beforeHash := passwordHash(alice.ID)
		w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "不应保存", "password": "123"}))
		if w.Code != 400 || !strings.Contains(w.Body.String(), "密码需") {
			t.Fatalf("short password = %d %s", w.Code, w.Body.String())
		}
		stored, _ := s.User(alice.ID)
		if stored.ChineseName != "爱丽丝新" {
			t.Fatalf("chinese name must not change: %q", stored.ChineseName)
		}
		if passwordHash(alice.ID) != beforeHash {
			t.Fatal("password hash must not change on rejected request")
		}
	})

	t.Run("invalid chinese name rejects whole update including password", func(t *testing.T) {
		beforeHash := passwordHash(alice.ID)
		for _, name := range []string{strings.Repeat("张", 33), "张\n三", "张\t三", "张\u2028三", "张\u2029三"} {
			w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": name, "password": "should-not-apply-pass"}))
			if w.Code != 400 || !strings.Contains(w.Body.String(), "中文名") || !strings.Contains(w.Body.String(), "1–32") {
				t.Fatalf("invalid %q = %d %s", name, w.Code, w.Body.String())
			}
			stored, _ := s.User(alice.ID)
			if stored.ChineseName != "爱丽丝新" {
				t.Fatalf("chinese name changed on invalid input: %q", stored.ChineseName)
			}
			if passwordHash(alice.ID) != beforeHash {
				t.Fatal("password hash changed on invalid chinese name")
			}
		}
	})

	t.Run("no local password account rejects password but allows rename only", func(t *testing.T) {
		w := client.call(owner, "PUT", ghostPath, origin, jsonBody(t, map[string]any{"chineseName": "幽灵", "password": "ghost-new-pass"}))
		if w.Code != 400 || !strings.Contains(w.Body.String(), "该账号不是用户名密码账号") {
			t.Fatalf("ghost with password = %d %s", w.Code, w.Body.String())
		}
		stored, _ := s.User(ghost.ID)
		if stored.ChineseName != "ghost" {
			t.Fatalf("ghost name must not change on rejected request: %q", stored.ChineseName)
		}
		if s.CheckLocalPassword(ghost.ID, "ghost-new-pass") {
			t.Fatal("no local password may be created")
		}

		w = client.call(owner, "PUT", ghostPath, origin, jsonBody(t, map[string]any{"chineseName": "幽灵"}))
		if w.Code != 200 {
			t.Fatalf("ghost rename = %d %s", w.Code, w.Body.String())
		}
		var account repo.PlatformAccount
		if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil {
			t.Fatal(err)
		}
		if account.UserID != ghost.ID || account.ChineseName != "幽灵" || account.Password {
			t.Fatalf("ghost account = %+v", account)
		}
	})

	t.Run("empty chinese name falls back to login name", func(t *testing.T) {
		w := client.call(owner, "PUT", ghostPath, origin, jsonBody(t, map[string]any{"chineseName": "   "}))
		if w.Code != 200 {
			t.Fatalf("clear = %d %s", w.Code, w.Body.String())
		}
		var account repo.PlatformAccount
		if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil {
			t.Fatal(err)
		}
		if account.ChineseName != "ghost" {
			t.Fatalf("cleared chinese name = %q", account.ChineseName)
		}
	})

	t.Run("permissions and origin checks", func(t *testing.T) {
		body := jsonBody(t, map[string]any{"chineseName": "越权"})
		if w := client.call(member, "PUT", alicePath, origin, body); w.Code != 403 {
			t.Fatalf("member = %d %s", w.Code, w.Body.String())
		}
		if w := client.call(nil, "PUT", alicePath, origin, body); w.Code != 403 {
			t.Fatalf("anonymous = %d %s", w.Code, w.Body.String())
		}
		for _, badOrigin := range []string{"https://attacker.invalid", ""} {
			if w := client.call(owner, "PUT", alicePath, badOrigin, body); w.Code != 403 {
				t.Fatalf("origin %q = %d %s", badOrigin, w.Code, w.Body.String())
			}
		}
		stored, _ := s.User(alice.ID)
		if stored.ChineseName != "爱丽丝新" {
			t.Fatalf("chinese name changed after forbidden requests: %q", stored.ChineseName)
		}
	})

	t.Run("invalid id, missing account, malformed body", func(t *testing.T) {
		for _, path := range []string{"/api/platform/accounts/abc/profile", "/api/platform/accounts/0/profile"} {
			if w := client.call(owner, "PUT", path, origin, jsonBody(t, map[string]any{"chineseName": "张三"})); w.Code != 400 {
				t.Fatalf("id %s = %d %s", path, w.Code, w.Body.String())
			}
		}
		if w := client.call(owner, "PUT", "/api/platform/accounts/999999/profile", origin, jsonBody(t, map[string]any{"chineseName": "张三"})); w.Code != 404 || !strings.Contains(w.Body.String(), "账号不存在") {
			t.Fatalf("missing account = %d %s", w.Code, w.Body.String())
		}
		for _, raw := range []string{`{}`, `{"chineseName":null}`, `{"password":"valid-pass"}`, `{"chineseName":"张三","extra":1}`, `{`, `{"chineseName":"张三"}{"chineseName":"李四"}`} {
			if w := client.call(owner, "PUT", alicePath, origin, raw); w.Code != 400 {
				t.Fatalf("body %s = %d %s", raw, w.Code, w.Body.String())
			}
		}
		stored, _ := s.User(alice.ID)
		if stored.ChineseName != "爱丽丝新" {
			t.Fatalf("chinese name changed after invalid requests: %q", stored.ChineseName)
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		w := client.call(owner, "GET", alicePath, "", "")
		if w.Code != 405 || !strings.Contains(w.Body.String(), "method not allowed") {
			t.Fatalf("GET = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("password length boundaries 6 and 72 accepted, 73 rejected", func(t *testing.T) {
		minPassword := "123456"
		w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "爱丽丝六位", "password": minPassword}))
		if w.Code != 200 {
			t.Fatalf("min password = %d %s", w.Code, w.Body.String())
		}
		if !s.CheckLocalPassword(alice.ID, minPassword) || loginAttempt("alice", minPassword).Code != 200 {
			t.Fatal("6-byte password should work")
		}
		if stored, _ := s.User(alice.ID); stored.ChineseName != "爱丽丝六位" {
			t.Fatalf("chinese name = %q", stored.ChineseName)
		}

		maxPassword := strings.Repeat("a", 72)
		w = client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "爱丽丝七十二", "password": maxPassword}))
		if w.Code != 200 {
			t.Fatalf("max password = %d %s", w.Code, w.Body.String())
		}
		if !s.CheckLocalPassword(alice.ID, maxPassword) || loginAttempt("alice", maxPassword).Code != 200 {
			t.Fatal("72-byte password should work")
		}
		if stored, _ := s.User(alice.ID); stored.ChineseName != "爱丽丝七十二" {
			t.Fatalf("chinese name = %q", stored.ChineseName)
		}

		beforeHash := passwordHash(alice.ID)
		w = client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "不应保存七十三", "password": strings.Repeat("a", 73)}))
		if w.Code != 400 {
			t.Fatalf("73-byte password = %d %s", w.Code, w.Body.String())
		}
		if stored, _ := s.User(alice.ID); stored.ChineseName != "爱丽丝七十二" {
			t.Fatalf("chinese name must stay on 73-byte rejection: %q", stored.ChineseName)
		}
		if passwordHash(alice.ID) != beforeHash || !s.CheckLocalPassword(alice.ID, maxPassword) {
			t.Fatal("password must stay unchanged on 73-byte rejection")
		}
	})

	t.Run("password write failure rolls back chinese name", func(t *testing.T) {
		before, _ := s.User(alice.ID)
		beforeHash := passwordHash(alice.ID)
		for _, stmt := range []string{
			"CREATE TRIGGER fail_local_accounts_insert BEFORE INSERT ON local_accounts BEGIN SELECT RAISE(ABORT, 'forced failure'); END",
			"CREATE TRIGGER fail_local_accounts_update BEFORE UPDATE ON local_accounts BEGIN SELECT RAISE(ABORT, 'forced failure'); END",
		} {
			if err := s.DB.Exec(stmt).Error; err != nil {
				t.Skipf("sqlite trigger unavailable: %v", err)
			}
		}
		defer func() {
			s.DB.Exec("DROP TRIGGER IF EXISTS fail_local_accounts_insert")
			s.DB.Exec("DROP TRIGGER IF EXISTS fail_local_accounts_update")
		}()
		w := client.call(owner, "PUT", alicePath, origin, jsonBody(t, map[string]any{"chineseName": "事务回滚名", "password": "{{SECRET_txrollback1}}"}))
		if w.Code == 200 {
			t.Fatalf("forced password failure must not succeed: %d %s", w.Code, w.Body.String())
		}
		after, _ := s.User(alice.ID)
		if after.ChineseName != before.ChineseName {
			t.Fatalf("chinese name must roll back: %q -> %q", before.ChineseName, after.ChineseName)
		}
		if passwordHash(alice.ID) != beforeHash {
			t.Fatal("password hash must roll back")
		}
	})
}

func TestPlatformAccountCreateDefaultsChineseName(t *testing.T) {
	s, client, owner, _ := platformSettingsFixture(t)
	const origin = "http://localhost"
	// 创建接口不新增中文名字段：即使请求携带也按登录名落库。
	body := jsonBody(t, map[string]any{"loginName": "cn_create_new", "password": "create-pass", "admin": false, "chineseName": "戴夫"})
	w := client.call(owner, "POST", "/api/platform/accounts", origin, body)
	if w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var created repo.PlatformAccount
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.LoginName != "cn_create_new" || created.ChineseName != "cn_create_new" || !created.Password {
		t.Fatalf("created = %+v", created)
	}
	stored, ok := s.UserByLoginName("cn_create_new")
	if !ok || stored.ChineseName != "cn_create_new" {
		t.Fatalf("stored = %+v ok=%v", stored, ok)
	}

	// 既有重置密码接口仍然可用。
	resetPath := fmt.Sprintf("/api/platform/accounts/%d/password", created.UserID)
	w = client.call(owner, "PUT", resetPath, origin, jsonBody(t, map[string]any{"password": "reset-pass-2"}))
	if w.Code != 200 {
		t.Fatalf("legacy reset = %d %s", w.Code, w.Body.String())
	}
	if !s.CheckLocalPassword(created.UserID, "reset-pass-2") {
		t.Fatal("legacy reset password did not apply")
	}
}

func TestLocalProfileSyncsAuthCurrentCookieAndGateway(t *testing.T) {
	s, client, owner, member := platformSettingsFixture(t)
	const origin = "http://localhost"
	ownerUser, _ := s.UserByLoginName("owner")
	memberUser, _ := s.UserByLoginName("member")

	parseCurrent := func(w *httptest.ResponseRecorder) auth.User {
		t.Helper()
		if w.Code != 200 {
			t.Fatalf("auth/current = %d %s", w.Code, w.Body.String())
		}
		var payload struct {
			User auth.User `json:"user"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.User
	}

	// Cookie 会话：改名后 /api/auth/current 立即返回数据库新值。
	w := client.call(owner, "PUT", fmt.Sprintf("/api/users/%d/profile", ownerUser.ID), origin, jsonBody(t, map[string]any{"chineseName": "项目负责人"}))
	if w.Code != 200 {
		t.Fatalf("owner update = %d %s", w.Code, w.Body.String())
	}
	current := parseCurrent(client.call(owner, "GET", "/api/auth/current", "", ""))
	if current.LoginName != "owner" || current.ChineseName != "项目负责人" {
		t.Fatalf("cookie current user = %+v", current)
	}

	// 网关/SSO 账号（无本地密码）已有非空中文名，本人本地改名后同时经
	// Cookie 会话与网关身份请求 /api/auth/current 都返回新值。
	if err := s.PutUser(domain.User{LoginName: "cn_sso_gateway", ChineseName: "网关原名称"}); err != nil {
		t.Fatal(err)
	}
	ssoUser, ok := s.UserByLoginName("cn_sso_gateway")
	if !ok || ssoUser.ChineseName != "网关原名称" {
		t.Fatalf("seeded gateway user = %+v ok=%v", ssoUser, ok)
	}
	t.Setenv("AGENTFLOW_TRUST_IDENTITY_HEADERS", "true")
	t.Setenv("AGENTFLOW_IDENTITY_HEADER_SECRET", "")
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "false")

	gatewayUser, setCookie := gatewayCurrent(t, client.h, map[string]string{"Staffname": "cn_sso_gateway"})
	if gatewayUser.IsGuest || gatewayUser.LoginName != "cn_sso_gateway" || gatewayUser.ChineseName != "网关原名称" {
		t.Fatalf("gateway before rename = %+v", gatewayUser)
	}
	if !strings.Contains(setCookie, authCookieName+"=") {
		t.Fatalf("gateway did not set auth cookie: %q", setCookie)
	}
	resp := &http.Response{Header: http.Header{"Set-Cookie": []string{setCookie}}}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("could not parse gateway cookie")
	}
	sessionCookie := cookies[0]

	w = client.call(sessionCookie, "PUT", fmt.Sprintf("/api/users/%d/profile", ssoUser.ID), origin, jsonBody(t, map[string]any{"chineseName": "本地新名称"}))
	if w.Code != 200 {
		t.Fatalf("gateway user local update = %d %s", w.Code, w.Body.String())
	}
	var updated domain.User
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.ChineseName != "本地新名称" {
		t.Fatalf("updated = %+v", updated)
	}

	// Cookie 会话路径：改名前的旧 Cookie 也应读到数据库新值。
	current = parseCurrent(client.call(sessionCookie, "GET", "/api/auth/current", "", ""))
	if current.LoginName != "cn_sso_gateway" || current.ChineseName != "本地新名称" {
		t.Fatalf("gateway cookie current = %+v", current)
	}

	// 网关身份路径：Staffname 头仍是登录名，但响应中文名取数据库新值。
	gatewayUser, _ = gatewayCurrent(t, client.h, map[string]string{"Staffname": "cn_sso_gateway"})
	if gatewayUser.IsGuest || gatewayUser.ChineseName != "本地新名称" {
		t.Fatalf("gateway after rename = %+v", gatewayUser)
	}

	// 本地账号也验证 Cookie 与网关路径都不会覆盖本地新中文名。
	w = client.call(member, "PUT", fmt.Sprintf("/api/users/%d/profile", memberUser.ID), origin, jsonBody(t, map[string]any{"chineseName": "成员新名"}))
	if w.Code != 200 {
		t.Fatalf("member update = %d %s", w.Code, w.Body.String())
	}
	memberCurrent := parseCurrent(client.call(member, "GET", "/api/auth/current", "", ""))
	if memberCurrent.ChineseName != "成员新名" {
		t.Fatalf("member cookie current = %+v", memberCurrent)
	}
	gatewayMember, _ := gatewayCurrent(t, client.h, map[string]string{"Staffname": "member"})
	if gatewayMember.IsGuest || gatewayMember.ChineseName != "成员新名" {
		t.Fatalf("member gateway current = %+v", gatewayMember)
	}
}
