package repo

import (
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestUpdateUserChineseNameOnlyTouchesChineseName(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.PutUser(domain.User{
		LoginName: "profile_user", ChineseName: "旧中文名",
		StaffID: 42, DeptID: 7, DeptName: "平台部", PlatformRole: domain.PlatformRoleAdmin,
	}); err != nil {
		t.Fatal(err)
	}
	stored, ok := s.UserByLoginName("profile_user")
	if !ok {
		t.Fatal("seeded user missing")
	}
	if _, err := s.SetUserDisabled(stored.ID, true, "owner"); err != nil {
		t.Fatal(err)
	}

	updated, err := s.UpdateUserChineseName(stored.ID, "新中文名")
	if err != nil {
		t.Fatalf("UpdateUserChineseName: %v", err)
	}
	if updated.ID != stored.ID || updated.LoginName != "profile_user" || updated.ChineseName != "新中文名" {
		t.Fatalf("updated = %+v", updated)
	}
	again, ok := s.User(stored.ID)
	if !ok {
		t.Fatal("updated user missing")
	}
	if again.ChineseName != "新中文名" || again.StaffID != 42 || again.DeptID != 7 || again.DeptName != "平台部" ||
		again.PlatformRole != domain.PlatformRoleAdmin || !again.Disabled() {
		t.Fatalf("other fields must be preserved: %+v", again)
	}
	if again.CreatedAt.IsZero() || again.UpdatedAt.IsZero() {
		t.Fatalf("timestamps must be present: %+v", again)
	}
}

func TestUpdateUserChineseNameMissingUser(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for _, id := range []int64{0, 999999} {
		if _, err := s.UpdateUserChineseName(id, "张三"); err == nil {
			t.Fatalf("UpdateUserChineseName(%d) should fail", id)
		}
	}
}

func TestCreateLocalAccountWithChineseName(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	u, err := s.CreateLocalAccountWithChineseName("cn_created", "created-pass", "  张三  ", true)
	if err != nil {
		t.Fatal(err)
	}
	if u.LoginName != "cn_created" || u.ChineseName != "张三" {
		t.Fatalf("created = %+v", u)
	}
	if !s.CheckLocalPassword(u.ID, "created-pass") {
		t.Fatal("local password missing")
	}
	stored, _ := s.UserByLoginName("cn_created")
	if stored.ChineseName != "张三" || !domain.IsPlatformAdmin(stored) {
		t.Fatalf("stored = %+v", stored)
	}

	fallback, err := s.CreateLocalAccountWithChineseName("cn_fallback", "fallback-pass", "   ", false)
	if err != nil {
		t.Fatal(err)
	}
	if fallback.ChineseName != "cn_fallback" {
		t.Fatalf("blank chinese name should fall back to login: %+v", fallback)
	}

	legacy, err := s.CreateLocalAccount("cn_legacy_repo", "legacy-pass", false)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ChineseName != "cn_legacy_repo" {
		t.Fatalf("legacy CreateLocalAccount should default to login: %+v", legacy)
	}

	if _, err := s.CreateLocalAccountWithChineseName("cn_created", "another-pass", "李四", false); err != ErrLoginTaken {
		t.Fatalf("duplicate login error = %v", err)
	}
	if _, err := s.CreateLocalAccountWithChineseName("cn_short_pass", "123", "李四", false); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("short password error = %v", err)
	}
}

func TestUpdateUserChineseNameAndPassword(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	u, err := s.CreateLocalAccountWithChineseName("tx_ok", "old-pass", "旧名", false)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdateUserChineseNameAndPassword(u.ID, "新名", "new-pass")
	if err != nil {
		t.Fatalf("UpdateUserChineseNameAndPassword: %v", err)
	}
	if updated.ID != u.ID || updated.LoginName != "tx_ok" || updated.ChineseName != "新名" {
		t.Fatalf("updated = %+v", updated)
	}
	if s.CheckLocalPassword(u.ID, "old-pass") || !s.CheckLocalPassword(u.ID, "new-pass") {
		t.Fatal("local password should change to new value")
	}

	if _, err := s.UpdateUserChineseNameAndPassword(u.ID, "不应保存", "123"); err == nil {
		t.Fatal("short password should fail")
	}
	if stored, _ := s.User(u.ID); stored.ChineseName != "新名" || !s.CheckLocalPassword(u.ID, "new-pass") {
		t.Fatal("failed update must keep chinese name and password")
	}
	if _, err := s.UpdateUserChineseNameAndPassword(999999, "不存在", "valid-pass"); err == nil {
		t.Fatal("missing user should fail")
	}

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
	if _, err := s.UpdateUserChineseNameAndPassword(u.ID, "事务回滚名", "rollback-pass"); err == nil {
		t.Fatal("forced local account write failure should fail")
	}
	stored, _ := s.User(u.ID)
	if stored.ChineseName != "新名" || !s.CheckLocalPassword(u.ID, "new-pass") {
		t.Fatalf("failed transaction must roll back: %+v", stored)
	}
}
