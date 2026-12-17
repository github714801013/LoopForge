package web

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func readWebTestFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestChineseNameFrontendEntryPoints(t *testing.T) {
	loginHTML := readWebTestFile(t, "login.html")
	for _, want := range []string{
		`id="chineseNameField"`,
		`for="loginChineseName"`,
		`id="loginChineseName"`,
		`name="chineseName"`,
		`maxlength="32"`,
		`autocomplete="name"`,
		`placeholder="留空则使用用户名"`,
		`中文名（选填）`,
	} {
		if !strings.Contains(loginHTML, want) {
			t.Fatalf("login.html is missing %q", want)
		}
	}

	loginJS := readWebTestFile(t, "login.js")
	for _, want := range []string{
		`chineseNameField`,
		`chineseNameError`,
		`/api/auth/register`,
		`requestBody.chineseName = chineseName`,
		`form.elements.chineseName`,
	} {
		if !strings.Contains(loginJS, want) {
			t.Fatalf("login.js is missing %q", want)
		}
	}

	workbench := readWebTestFile(t, "app/workbench.js")
	for _, want := range []string{
		`function chineseNameError(`,
		`function personalAccountHTML(`,
		`id="personalEditNameBtn"`,
		`id="personalProfileForm"`,
		`id="personalChineseName"`,
		`placeholder`,
		`id="personalProfileError"`,
		`id="personalProfileCancel"`,
		`/api/users/${encodeURIComponent(current.id)}/profile`,
		`state.currentUser={...state.currentUser,...saved,isGuest:false}`,
		`state.data.users=state.data.users.map`,
		`renderUserBadge()`,
		`toast(lfT('中文名已保存','Chinese name saved'),'ok')`,
		`id="uppEditNameBtn"`,
		`switchView('settings')`,
		`function platformAccountEditorHTML(`,
		`data-reset-account`,
		`data-reset-form`,
		`data-reset-cancel`,
		`data-reset-error`,
		`/api/platform/accounts/${encodeURIComponent(editingId)}/profile`,
		`chineseNameError(chineseName)`,
		`platformPasswordTooShort()`,
		`toast(lfT('密码已重置','Password reset'),'ok')`,
	} {
		if !strings.Contains(workbench, want) {
			t.Fatalf("app/workbench.js is missing %q", want)
		}
	}
	if strings.Contains(workbench, ">重置密码</button>") || strings.Contains(workbench, "重置密码</button>") {
		t.Fatal("member accounts must show 编辑 instead of the old 重置密码 button")
	}
	if !strings.Contains(workbench, `lfT('编辑','Edit')`) {
		t.Fatal("member account row should render the 编辑 action")
	}

	css := readWebTestFile(t, "platform.css")
	for _, want := range []string{
		`.personal-account-form`,
		`.personal-account-field`,
		`.personal-account-error`,
		`.platform-account-field`,
		`.platform-account-error`,
		`.platform-account-reset-actions`,
		`.is-invalid`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("platform.css is missing %q", want)
		}
	}

	en := readWebTestFile(t, "i18n-en.js")
	for _, want := range []string{
		`"修改中文名":"Change Chinese name"`,
		`"中文名（选填）":"Chinese name (optional)"`,
		`"留空则使用用户名":"Leave blank to use your username"`,
		`"留空则使用登录名":"Leave blank to use your login name"`,
		`"留空则不修改，至少 6 位":"Leave blank to keep the current password (min 6 characters)"`,
		`"中文名已保存":"Chinese name saved"`,
		`"中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试":"Chinese name must be 1–32 characters and must not contain line breaks or control characters. Please try again."`,
	} {
		if !strings.Contains(en, want) {
			t.Fatalf("i18n-en.js is missing %q", want)
		}
	}
}

func TestChineseNameLoginPageBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const source = fs.readFileSync(process.argv[1], 'utf8');
function makeEl(id) {
  return {
    id, hidden: false, textContent: '', value: '', disabled: false, autocomplete: '', required: false,
    focused: 0, focus() { this.focused++; }, onclick: null, onsubmit: null,
  };
}
const ids = ['loginTheme','loginSubtitle','setupNotice','confirmField','passwordRule','loginSubmit','loginSwitch','switchText','switchMode','loginContact','loginError','chineseNameField','loginForm'];
const elements = Object.fromEntries(ids.map(id => [id, makeEl(id)]));
const login = makeEl('login');
const password = makeEl('password');
const confirm = makeEl('confirm');
const chineseName = makeEl('chineseName');
const loginForm = elements.loginForm;
loginForm.elements = {login, password, confirm, chineseName};
const fetchCalls = [];
let setupState = {signupEnabled: true, needsSetup: false};
let nextResponse = {ok: true, status: 200, json: async () => ({user: {id: 1, chineseName: '测试用户甲'}, admin: false})};
global.fetch = async (url, options) => {
  fetchCalls.push({url, options: options || {}});
  if (url === '/api/auth/setup') return {ok: true, status: 200, json: async () => setupState};
  return nextResponse;
};
global.document = {getElementById: id => elements[id] || null, documentElement: {dataset: {}}};
global.window = {lfT: (zh, en) => zh, addEventListener() {}};
global.sessionStorage = {getItem() { return null; }, setItem() {}, removeItem() {}};
global.location = {hash: '', pathname: '/login.html', search: '', replace() {}};
global.history = {state: null, replaceState() {}};
eval(source + ';globalThis.__api = {setMode, render, getMode: () => mode};');
(async () => {
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.equal(__api.getMode(), 'login');
  assert.equal(elements.chineseNameField.hidden, true, 'login mode hides the optional chinese name field');

  // First-run setup shows the field too.
  __api.setMode('setup');
  assert.equal(elements.chineseNameField.hidden, false, 'setup mode shows the optional chinese name field');

  // Register mode shows the field and validates before sending.
  __api.setMode('register');
  assert.equal(elements.chineseNameField.hidden, false);
  login.value = 'alice_cn';
  password.value = 'secret1';
  confirm.value = 'secret1';
  chineseName.value = 'a'.repeat(33);
  const beforeInvalid = fetchCalls.length;
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(fetchCalls.length, beforeInvalid, 'invalid chinese name must block register request');
  assert.ok(elements.loginError.textContent.includes('中文名'));
  assert.ok(elements.loginError.textContent.includes('1–32'));
  assert.equal(chineseName.focused, 1, 'invalid chinese name input should be focused');
  assert.equal(elements.loginSubmit.disabled, false, 'submit button stays usable after validation error');

  chineseName.value = '张\n三';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(fetchCalls.length, beforeInvalid, 'control characters must block register request');
  assert.ok(elements.loginError.textContent.includes('中文名'));

  chineseName.value = '  测试用户甲  ';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(fetchCalls.length, beforeInvalid + 1);
  const registerCall = fetchCalls.at(-1);
  assert.equal(registerCall.url, '/api/auth/register');
  assert.deepEqual(JSON.parse(registerCall.options.body), {login: 'alice_cn', password: 'secret1', chineseName: '测试用户甲'});
  assert.equal(elements.loginError.textContent, '');

  // Backend validation errors land in #loginError and re-enable the button.
  elements.loginSubmit.disabled = false;
  nextResponse = {ok: false, status: 400, json: async () => ({error: '中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试'})};
  chineseName.value = '张三';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(elements.loginError.textContent, '中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试');
  assert.equal(elements.loginSubmit.disabled, false, 'failed request re-enables submit');

  // Login mode hides the field and never sends chineseName.
  __api.setMode('login');
  assert.equal(elements.chineseNameField.hidden, true);
  nextResponse = {ok: true, status: 200, json: async () => ({user: {id: 1}})};
  login.value = 'alice_cn';
  password.value = 'secret1';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  const loginCall = fetchCalls.at(-1);
  assert.equal(loginCall.url, '/api/auth/password');
  const loginBody = JSON.parse(loginCall.options.body);
  assert.equal(Object.hasOwn(loginBody, 'chineseName'), false, 'login request must omit chineseName');
})().catch(error => { console.error(error); process.exit(1); });
`
	cmd := exec.Command(node, "-e", script, "login.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("login page behavior check failed: %v\n%s", err, out)
	}
}

func TestChineseNameFrontendHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const code = fs.readFileSync(process.argv[1], 'utf8');
const escapeHTML = v => String(v ?? '').replace(/[&<>'"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));
const lfT = (zh, en) => zh;
const userAvatarHTML = () => '<img class="avatar">';
const userDisplay = u => u.loginName || '';
eval(code.slice(code.indexOf('const CHINESE_NAME_RULE_ERROR='), code.indexOf('async function renderPersonalSettings(')) + ';globalThis.__h = {chineseNameError, personalAccountHTML};');
eval(code.slice(code.indexOf('function platformAccountEditorHTML('), code.indexOf('async function loadPlatformAccounts(')) + ';globalThis.__p = {platformAccountEditorHTML};');

const helpers = __h;
assert.equal(helpers.chineseNameError(''), '');
assert.equal(helpers.chineseNameError('   '), '');
assert.equal(helpers.chineseNameError(' 张三 '), '');
assert.equal(helpers.chineseNameError('张'.repeat(32)), '');
assert.equal(helpers.chineseNameError('😀'.repeat(32)), '');
for (const bad of ['张'.repeat(33), '😀'.repeat(33), '张\n三', '张\r三', '张\t三', '张\u0000三', '张\u007f三']) {
  const message = helpers.chineseNameError(bad);
  assert.ok(message.includes('中文名'), JSON.stringify(bad) + ' error should mention 中文名');
  assert.ok(message.includes('1–32'), JSON.stringify(bad) + ' error should mention 1–32');
}
for (const good of ['张·三', '张-三', 'Zhang San 2', 'A_B']) {
  assert.equal(helpers.chineseNameError(good), '', JSON.stringify(good) + ' should be accepted');
}

const user = {id: 7, loginName: 'alice&<', chineseName: '弹窗<script>"&'};
const summary = helpers.personalAccountHTML(user, false);
assert.ok(summary.includes('id="personalEditNameBtn"'));
assert.ok(summary.includes('修改中文名'));
assert.ok(summary.includes('&lt;script&gt;'));
assert.ok(summary.includes('alice&amp;&lt;'));
assert.ok(!summary.includes('<script>'), 'user text must be escaped');
assert.ok(!summary.includes('personalProfileForm'), 'summary must not include the edit form');

const editing = helpers.personalAccountHTML(user, true);
for (const want of [
  'id="personalProfileForm"', 'id="personalChineseName"', 'name="chineseName"', 'maxlength="32"',
  'autocomplete="name"', 'for="personalChineseName"', 'id="personalProfileError"', 'role="alert"',
  'id="personalProfileCancel"', 'type="submit"', 'type="button"', '保存', '取消', '留空则使用登录名',
  'value="弹窗&lt;script&gt;&quot;&amp;"',
]) {
  assert.ok(editing.includes(want), 'editing form is missing ' + want);
}
assert.ok(!editing.includes('id="personalEditNameBtn"'));
assert.ok(!editing.includes('<script>'), 'prefilled value must be escaped');
assert.ok(helpers.personalAccountHTML({...user, chineseName: ''}, true).includes('value=""'));

const platformHelpers = __p;
const local = platformHelpers.platformAccountEditorHTML({userId: 9, loginName: 'alice', chineseName: '爱丽丝 <b>"&', password: true});
for (const want of [
  'data-reset-form="9"', 'name="chineseName"', 'maxlength="32"', 'autocomplete="off"',
  'value="爱丽丝 &lt;b&gt;&quot;&amp;"', 'type="password"', 'name="password"', 'maxlength="72"',
  'autocomplete="new-password"', 'data-reset-generate', '留空则不修改', 'data-reset-error', 'role="alert"',
  'data-reset-cancel', '保存', '取消',
]) {
  assert.ok(local.includes(want), 'local-password editor is missing ' + want);
}
assert.ok(!local.includes('<b>"&'), 'chinese name must be escaped');
assert.ok(!local.includes('<script>'));

const gateway = platformHelpers.platformAccountEditorHTML({userId: 10, loginName: 'ghost', chineseName: '', password: false});
assert.ok(gateway.includes('data-reset-form="10"'));
assert.ok(gateway.includes('name="chineseName"'));
assert.ok(!gateway.includes('type="password"'), 'gateway-only accounts edit chinese name only');
assert.ok(!gateway.includes('data-reset-generate'));
assert.ok(gateway.includes('data-reset-cancel'));
`
	cmd := exec.Command(node, "-e", script, "app/workbench.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("frontend helper check failed: %v\n%s", err, out)
	}
}

func TestChineseNameProfilePopoverBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const code = fs.readFileSync(process.argv[1], 'utf8');
const escapeHTML = v => String(v ?? '').replace(/[&<>'"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));
const makeClassList = () => { const set = new Set(); return {add(...v){v.forEach(x=>set.add(x))},remove(...v){v.forEach(x=>set.delete(x))},contains(v){return set.has(v)}}; };
const makeEl = () => ({classList: makeClassList(), attrs: {}, setAttribute(k, v){this.attrs[k]=String(v)}, getAttribute(k){return this.attrs[k] ?? null}, innerHTML: '', textContent: '', title: '', querySelector(){return null}, querySelectorAll(){return []}});
const wrap = makeEl(), badge = makeEl(), nameEl = makeEl(), avatarEl = makeEl(), popover = makeEl();
const buttons = {};
popover.querySelector = sel => {
  if (sel === '#uppLogoutBtn' || sel === '#uppEditNameBtn' || sel === '#uppLoginBtn') {
    if (!buttons[sel]) buttons[sel] = makeEl();
    return buttons[sel];
  }
  return null;
};
const elements = {'#userProfileWrap': wrap, '#userBadge': badge, '#userName': nameEl, '#userAvatarText': avatarEl, '#userProfilePopover': popover};
global.$ = sel => elements[sel] || null;
global.document = {querySelector: sel => sel.startsWith('meta') || sel === '.loopforge-build' ? null : (elements[sel] || null)};
global.window = {addEventListener() {}, AgentFlowHarnessIcons: {hydrate() {}}};
global.sessionStorage = {getItem() { return null; }};
global.state = {currentUser: {isGuest: true}, data: {users: []}};
let switched = null;
global.switchView = view => { switched = view; };
eval(code.slice(code.indexOf('function renderUserProfilePopover()'), code.indexOf('function renderDashboard()')));

renderUserBadge();
assert.ok(popover.innerHTML.includes('访客身份'));
assert.ok(!popover.innerHTML.includes('修改中文名'), 'guest popover must not show the edit entry');
assert.ok(!popover.innerHTML.includes('uppEditNameBtn'));
assert.equal(buttons['#uppEditNameBtn'], undefined);

state.currentUser = {isGuest: false, id: 7, loginName: 'alice', chineseName: '弹窗名称', staffId: 1001, deptName: '技术架构部'};
renderUserBadge();
assert.equal(nameEl.textContent, '弹窗名称');
assert.ok(popover.innerHTML.includes('弹窗名称'));
assert.ok(popover.innerHTML.includes('修改中文名'));
assert.ok(popover.innerHTML.includes('id="uppEditNameBtn"'));
const editBtn = buttons['#uppEditNameBtn'];
assert.ok(editBtn && typeof editBtn.onclick === 'function');
wrap.classList.add('is-open');
badge.setAttribute('aria-expanded', 'true');
editBtn.onclick();
assert.equal(wrap.classList.contains('is-open'), false, 'clicking edit closes the popover');
assert.equal(badge.getAttribute('aria-expanded'), 'false');
assert.equal(switched, 'settings');

state.currentUser = {isGuest: false, id: 8, loginName: 'bob', chineseName: '', staffId: 1002};
renderUserBadge();
assert.equal(nameEl.textContent, 'bob', 'display name falls back to login name');
assert.ok(popover.innerHTML.includes('bob'));
`
	cmd := exec.Command(node, "-e", script, "app/workbench.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("profile popover check failed: %v\n%s", err, out)
	}
}
