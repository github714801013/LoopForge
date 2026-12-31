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

  chineseName.value = '张' + String.fromCharCode(0x2028) + '三';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(fetchCalls.length, beforeInvalid, 'line separator must block register request');

  chineseName.value = '张' + String.fromCharCode(0x2029) + '三';
  await loginForm.onsubmit({preventDefault() {}, currentTarget: loginForm});
  assert.equal(fetchCalls.length, beforeInvalid, 'paragraph separator must block register request');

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
for (const bad of ['张'.repeat(33), '😀'.repeat(33), '张\n三', '张\r三', '张\t三', '张\u0000三', '张\u007f三', '张' + String.fromCharCode(0x2028) + '三', '张' + String.fromCharCode(0x2029) + '三']) {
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

func TestChineseNamePersonalSettingsBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const code = fs.readFileSync(process.argv[1], 'utf8');
const decodeEntities = s => String(s ?? '').replace(/&(amp|lt|gt|quot|#39);/g, (_, n) => ({amp:'&',lt:'<',gt:'>',quot:'"','#39':"'"}[n]));
const escapeHTML = v => String(v ?? '').replace(/[&<>'"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));
const lfT = (zh, en) => zh;
const userDisplay = u => u.loginName || '';
const makeClassList = () => { const set = new Set(); return {add(...v){v.forEach(x=>set.add(x))},remove(...v){v.forEach(x=>set.delete(x))},toggle(v,force){const on=force===undefined?!set.has(v):!!force;on?set.add(v):set.delete(v);return on},contains(v){return set.has(v)}}; };
function makeInput(value = '') {
  return {value, classList: makeClassList(), attrs: {}, focused: 0,
    setAttribute(k, v) { this.attrs[k] = String(v); }, removeAttribute(k) { delete this.attrs[k]; },
    getAttribute(k) { return this.attrs[k] ?? null; }, focus() { this.focused++; }, oninput: null};
}
function makeButton(text = '') {
  return {textContent: text, innerHTML: '', title: '', hidden: false, disabled: false, classList: makeClassList(), attrs: {}, focused: 0,
    setAttribute(k, v) { this.attrs[k] = String(v); }, removeAttribute(k) { delete this.attrs[k]; }, focus() { this.focused++; }, onclick: null};
}
function makeEditableAccount() {
  return {
    hidden: false, classList: makeClassList(), _html: '', _editBtn: null, _form: null,
    get innerHTML() { return this._html; },
    set innerHTML(html) {
      this._html = html;
      this._editBtn = html.includes('id="personalEditNameBtn"') ? makeButton('修改中文名') : null;
      this._form = null;
      if (!html.includes('id="personalProfileForm"')) return;
      const match = html.match(/id="personalChineseName"[^>]*value="([^"]*)"/);
      const chineseInput = makeInput(decodeEntities(match ? match[1] : ''));
      const errorEl = {textContent: '', hidden: true};
      const cancelBtn = makeButton('取消');
      const saveBtn = makeButton('保存');
      const buttons = [saveBtn, cancelBtn];
      this._form = {
        onsubmit: null, chineseInput, errorEl, cancelBtn, buttons,
        querySelector(sel) {
          if (sel === '#personalChineseName') return chineseInput;
          if (sel === '#personalProfileError') return errorEl;
          if (sel === '#personalProfileCancel') return cancelBtn;
          return null;
        },
        querySelectorAll(sel) { return sel === 'button' ? buttons : []; },
      };
    },
    querySelector(sel) {
      if (sel === '#personalEditNameBtn') return this._editBtn;
      if (sel === '#personalProfileForm') return this._form;
      if (sel === '#personalChineseName') return this._form?.chineseInput ?? null;
      return null;
    },
  };
}
const account = makeEditableAccount();
const panel = {innerHTML: '', classList: makeClassList(), querySelector: () => null, querySelectorAll: () => []};
const host = {innerHTML: '', querySelector: sel => sel === '#credentialPanel' ? panel : null};
const wrap = makeButton(), badge = makeButton(), nameEl = makeButton(), avatarEl = makeButton(), popover = makeButton();
popover.querySelector = sel => (sel === '#uppEditNameBtn' || sel === '#uppLogoutBtn' || sel === '#uppLoginBtn') ? makeButton() : null;
popover.querySelectorAll = () => [];
global.$ = sel => ({
  '#personalSettingsContent': host, '#personalSettingsAccount': account, '#userProfileWrap': wrap,
  '#userBadge': badge, '#userName': nameEl, '#userAvatarText': avatarEl, '#userProfilePopover': popover,
}[sel] ?? null);
global.document = {querySelector: () => null, querySelectorAll: () => []};
global.window = {lfT, addEventListener() {}, AgentFlowHarnessIcons: {hydrate() {}}};
global.sessionStorage = {getItem() { return null; }, setItem() {}, removeItem() {}};
global.location = {search: '', pathname: '/', hash: '', origin: 'http://localhost'};
global.history = {replaceState() {}};
global.setTimeout = () => 0;
const toasts = [];
global.toast = (message, kind) => toasts.push({message, kind});
global.state = {currentUser: {id: 7, loginName: 'alice', chineseName: '旧名', isGuest: false, deptName: '研发部'}, data: {users: [{id: 7, loginName: 'alice', chineseName: '旧名', deptName: '研发部'}]}, loginUrl: '/login.html'};
const userById = id => (state.data.users || []).find(u => Number(u.id) === Number(id));
const apiCalls = [];
let nextProfileResult = null;
const api = async (path, options = {}) => {
  apiCalls.push({path, method: options.method || 'GET', body: options.body});
  if (path === '/api/auth/gongfeng') return {enabled: false};
  if (path === '/api/users/7/profile') {
    if (nextProfileResult?.error) throw nextProfileResult.error;
    return nextProfileResult?.value;
  }
  return {};
};
const credentialWizard = null;
const closeCredentialWizard = () => {};
const bindCredentialPanel = () => {};
const renderCredentialPanel = () => {};
const loadCredentialEffortCatalogs = async () => [];
const refreshCredentialCatalogEfforts = () => {};
const hydrateCredentialIcons = () => {};
const refreshGitTokenStatus = async () => {};
const gitTokenVerifyFor = () => null;

eval(code.slice(code.indexOf('function renderUserProfilePopover()'), code.indexOf('function renderDashboard()')));
eval(code.slice(code.indexOf('const CHINESE_NAME_RULE_ERROR='), code.indexOf('// 谁能改通用模板')) + ';globalThis.__personal = {renderPersonalSettings};');

(async () => {
  await __personal.renderPersonalSettings();
  assert.ok(account.innerHTML.includes('旧名'));
  assert.ok(account.innerHTML.includes('修改中文名'));
  assert.ok(!account.innerHTML.includes('personalProfileForm'));

  account.querySelector('#personalEditNameBtn').onclick();
  let form = account.querySelector('#personalProfileForm');
  assert.ok(form, 'edit button opens the profile form');
  assert.equal(form.chineseInput.value, '旧名');
  assert.equal(form.chineseInput.focused, 1);

  form.chineseInput.value = '张' + String.fromCharCode(0x2028) + '三';
  const callsBefore = apiCalls.length;
  await form.onsubmit({preventDefault() {}});
  assert.equal(apiCalls.length, callsBefore, 'invalid chinese name must not call api');
  assert.ok(form.errorEl.textContent.includes('中文名'));
  assert.ok(form.errorEl.textContent.includes('1–32'));
  assert.equal(form.errorEl.hidden, false);
  assert.ok(form.chineseInput.classList.contains('is-invalid'));
  assert.equal(form.chineseInput.attrs['aria-invalid'], 'true');
  assert.ok(form.buttons.every(b => !b.disabled));
  assert.equal(account.querySelector('#personalProfileForm'), form, 'stays editing after validation failure');

  nextProfileResult = {error: new Error('中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试')};
  form.chineseInput.value = '服务端拒绝名';
  await form.onsubmit({preventDefault() {}});
  assert.equal(apiCalls.length, callsBefore + 1);
  assert.equal(apiCalls.at(-1).path, '/api/users/7/profile');
  assert.equal(apiCalls.at(-1).method, 'PUT');
  assert.deepEqual(JSON.parse(apiCalls.at(-1).body), {chineseName: '服务端拒绝名'});
  assert.ok(form.errorEl.textContent.includes('中文名'));
  assert.equal(form.errorEl.hidden, false);
  assert.ok(form.chineseInput.classList.contains('is-invalid'));
  assert.equal(form.chineseInput.attrs['aria-invalid'], 'true');
  assert.ok(form.buttons.every(b => !b.disabled));
  assert.equal(account.querySelector('#personalProfileForm'), form, 'stays editing after server failure');
  assert.equal(state.currentUser.chineseName, '旧名');

  nextProfileResult = {error: new Error('保存失败，请重试')};
  form.chineseInput.value = '再试一次';
  await form.onsubmit({preventDefault() {}});
  assert.equal(form.errorEl.textContent, '保存失败，请重试');
  assert.equal(form.errorEl.hidden, false);
  assert.equal(form.chineseInput.classList.contains('is-invalid'), false);
  assert.equal(form.chineseInput.attrs['aria-invalid'], undefined);
  assert.equal(account.querySelector('#personalProfileForm'), form);

  nextProfileResult = {value: {id: 7, loginName: 'alice', chineseName: '新名'}};
  form.chineseInput.value = '  新名  ';
  await form.onsubmit({preventDefault() {}});
  assert.deepEqual(JSON.parse(apiCalls.at(-1).body), {chineseName: '新名'});
  assert.equal(state.currentUser.chineseName, '新名');
  assert.equal(state.currentUser.isGuest, false);
  assert.equal(state.data.users.find(u => u.id === 7).chineseName, '新名');
  assert.equal(nameEl.textContent, '新名', 'badge updated after save');
  assert.ok(popover.innerHTML.includes('新名'), 'popover shows updated name');
  assert.ok(popover.innerHTML.includes('修改中文名'));
  assert.equal(toasts.at(-1).message, '中文名已保存');
  assert.equal(toasts.at(-1).kind, 'ok');
  assert.ok(account.innerHTML.includes('新名'));
  assert.ok(!account.innerHTML.includes('personalProfileForm'));
  assert.ok(account.innerHTML.includes('修改中文名'));

  account.querySelector('#personalEditNameBtn').onclick();
  form = account.querySelector('#personalProfileForm');
  form.chineseInput.value = '取消前输入';
  form.cancelBtn.onclick();
  assert.ok(!account.innerHTML.includes('personalProfileForm'));
  assert.ok(account.innerHTML.includes('新名'));
  assert.ok(account.querySelector('#personalEditNameBtn'));
})().catch(error => { console.error(error); process.exit(1); });
`
	cmd := exec.Command(node, "-e", script, "app/workbench.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("personal settings behavior check failed: %v\n%s", err, out)
	}
}

func TestChineseNamePlatformAccountsBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const code = fs.readFileSync(process.argv[1], 'utf8');
const decodeEntities = s => String(s ?? '').replace(/&(amp|lt|gt|quot|#39);/g, (_, n) => ({amp:'&',lt:'<',gt:'>',quot:'"','#39':"'"}[n]));
const escapeHTML = v => String(v ?? '').replace(/[&<>'"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));
const lfT = (zh, en) => zh;
const makeClassList = () => { const set = new Set(); return {add(...v){v.forEach(x=>set.add(x))},remove(...v){v.forEach(x=>set.delete(x))},toggle(v,force){const on=force===undefined?!set.has(v):!!force;on?set.add(v):set.delete(v);return on},contains(v){return set.has(v)}}; };
function parseAttrs(raw) {
  const attrs = {};
  for (const m of raw.matchAll(/([a-zA-Z0-9_-]+)(?:="([^"]*)")?/g)) attrs[m[1]] = m[2] === undefined ? '' : decodeEntities(m[2]);
  return attrs;
}
function makeInput(attrs, value) {
  return {value, attrs, classList: makeClassList(), focused: 0, oninput: null,
    setAttribute(k, v) { this.attrs[k] = String(v); }, removeAttribute(k) { delete this.attrs[k]; },
    getAttribute(k) { return this.attrs[k] ?? null; }, focus() { this.focused++; }};
}
function makeButton(attrs, text) {
  const btn = {textContent: text, attrs, dataset: {}, disabled: false, classList: makeClassList(), focused: 0, onclick: null,
    focus() { this.focused++; }, hasAttribute: k => Object.prototype.hasOwnProperty.call(attrs, k)};
  for (const [k, v] of Object.entries(attrs)) {
    const m = /^data-([a-z-]+)$/.exec(k);
    if (m) btn.dataset[m[1].replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = v;
  }
  return btn;
}
function makeList() {
  return {
    _html: '', _editButtons: [], _toggleButtons: [], _form: null, _chineseInput: null,
    get innerHTML() { return this._html; },
    set innerHTML(html) {
      this._html = html;
      this._editButtons = []; this._toggleButtons = []; this._form = null; this._chineseInput = null;
      for (const m of html.matchAll(/<button([^>]*)>([\s\S]*?)<\/button>/g)) {
        const attrs = parseAttrs(m[1]);
        const btn = makeButton(attrs, m[2]);
        if (Object.prototype.hasOwnProperty.call(attrs, 'data-reset-account')) this._editButtons.push(btn);
        if (Object.prototype.hasOwnProperty.call(attrs, 'data-disable-account') || Object.prototype.hasOwnProperty.call(attrs, 'data-enable-account')) this._toggleButtons.push(btn);
      }
      const formMatch = html.match(/<form([^>]*)data-reset-form="([^"]+)"([^>]*)>([\s\S]*?)<\/form>/);
      if (!formMatch) return;
      const formHTML = formMatch[4];
      const inputs = {};
      for (const m of formHTML.matchAll(/<input([^>]*)>/g)) {
        const attrs = parseAttrs(m[1]);
        inputs[attrs.name] = makeInput(attrs, attrs.value || '');
      }
      const errorMatch = formHTML.match(/<p[^>]*data-reset-error[^>]*>/);
      const errorEl = {textContent: '', hidden: !!(errorMatch && /\bhidden\b/.test(errorMatch[0]))};
      const formButtons = [];
      for (const m of formHTML.matchAll(/<button([^>]*)>([\s\S]*?)<\/button>/g)) {
        formButtons.push(makeButton(parseAttrs(m[1]), m[2]));
      }
      const findBtn = attr => formButtons.find(b => b.hasAttribute(attr)) || null;
      const cancelBtn = findBtn('data-reset-cancel');
      const generateBtn = findBtn('data-reset-generate');
      const chineseInput = inputs.chineseName || null;
      const passwordInput = inputs.password || null;
      const form = {
        onsubmit: null,
        querySelector(sel) {
          if (sel === 'input[name="chineseName"]') return chineseInput;
          if (sel === 'input[name="password"]') return passwordInput;
          if (sel === '[data-reset-error]') return errorEl;
          if (sel === '[data-reset-cancel]') return cancelBtn;
          if (sel === '[data-reset-generate]') return generateBtn;
          return null;
        },
        querySelectorAll(sel) { return sel === 'button' ? formButtons : []; },
      };
      this._form = form;
      this._chineseInput = chineseInput;
    },
    querySelector(sel) {
      if (sel === '[data-reset-form]') return this._form;
      if (sel === '[data-reset-form] input[name="chineseName"]') return this._chineseInput;
      const m = /^\[data-reset-account="(\d+)"\]$/.exec(sel);
      if (m) return this._editButtons.find(b => b.dataset.resetAccount === m[1]) || null;
      return null;
    },
    querySelectorAll(sel) {
      if (sel === '[data-reset-account]') return this._editButtons;
      if (sel === '[data-disable-account],[data-enable-account]') return this._toggleButtons;
      return [];
    },
  };
}
let accounts = [
  {userId: 1, loginName: 'owner', chineseName: '老板', admin: true, password: true, disabled: false, codeBuddyApiKeyConfigured: false},
  {userId: 9, loginName: 'alice', chineseName: '爱丽丝', admin: false, password: true, disabled: false, codeBuddyApiKeyConfigured: false},
  {userId: 10, loginName: 'ghost', chineseName: '', admin: false, password: false, disabled: false, codeBuddyApiKeyConfigured: false},
  {userId: 11, loginName: 'carol', chineseName: '卡罗', admin: false, password: true, disabled: true, disabledAt: null, disabledBy: 'owner', codeBuddyApiKeyConfigured: false},
];
global.state = {
  currentUser: {id: 1, loginName: 'owner', chineseName: '老板', isGuest: false, deptName: '管理部'},
  data: {users: accounts.map(a => ({id: a.userId, loginName: a.loginName, chineseName: a.chineseName || a.loginName}))},
};
const userById = id => (state.data.users || []).find(u => Number(u.id) === Number(id));
const toasts = [];
const toast = (message, kind) => toasts.push({message, kind});
const apiCalls = [];
let apiFailure = null;
const api = async (path, options = {}) => {
  apiCalls.push({path, method: options.method || 'GET', body: options.body});
  if (apiFailure) { const error = apiFailure; apiFailure = null; throw error; }
  if (path === '/api/platform/accounts') return {accounts: accounts.map(a => ({...a})), signupEnabled: true};
  const m = /^\/api\/platform\/accounts\/(\d+)\/profile$/.exec(path);
  if (m) {
    const id = Number(m[1]);
    const input = JSON.parse(options.body);
    const existing = accounts.find(a => a.userId === id);
    const saved = {...existing, chineseName: String(input.chineseName || '').trim() || existing.loginName};
    if (Object.prototype.hasOwnProperty.call(input, 'password')) saved.password = true;
    accounts = accounts.map(a => a.userId === id ? saved : a);
    return saved;
  }
  return {};
};
const setPlatformTabCount = () => {};
const copyText = () => {};
const afConfirm = async () => true;
const loadPlatformAdmins = () => {};
const wrap = {classList: makeClassList()};
const badge = {classList: makeClassList(), attrs: {}, title: '', setAttribute(k, v) { this.attrs[k] = String(v); }};
const nameEl = {textContent: ''};
const avatarEl = {innerHTML: ''};
const popover = {innerHTML: '', querySelector(sel) { return (sel === '#uppEditNameBtn' || sel === '#uppLogoutBtn' || sel === '#uppLoginBtn') ? makeButton({}, '') : null; }, querySelectorAll: () => []};
global.$ = sel => ({
  '#userProfileWrap': wrap, '#userBadge': badge, '#userName': nameEl, '#userAvatarText': avatarEl, '#userProfilePopover': popover,
}[sel] ?? null);
global.document = {querySelector: () => null, querySelectorAll: () => []};
global.window = {lfT, addEventListener() {}, AgentFlowHarnessIcons: {hydrate() {}}, crypto: {getRandomValues(arr) { arr.fill(0); return arr; }}};
global.sessionStorage = {getItem() { return null; }, setItem() {}, removeItem() {}};
global.location = {origin: 'http://localhost', search: '', pathname: '/', hash: ''};
const list = makeList();
const search = {value: '', oninput: null};
const createGenerate = makeButton({}, '随机生成');
const createForm = {elements: {}, onsubmit: null, reset() {}, querySelector: sel => sel === '[data-account-generate]' ? createGenerate : null};
const created = {innerHTML: '', hidden: true, querySelector: sel => sel === '[data-copy-login]' ? makeButton({}, '复制登录信息') : null};
const card = {querySelector(sel) {
  if (sel === '#platformAccountList') return list;
  if (sel === '#platformAccountForm') return createForm;
  if (sel === '[data-account-created]') return created;
  if (sel === '[data-account-search]') return search;
  if (sel === '#platformAccountCountBadge') return {textContent: ''};
  if (sel === '[data-account-intro]') return {textContent: ''};
  return null;
}};
const host = {querySelector: sel => sel === '#platformAccountsCard' ? card : null};

eval(code.slice(code.indexOf('function renderUserProfilePopover()'), code.indexOf('function renderDashboard()')));
globalThis.renderUserBadge = renderUserBadge;
eval(code.slice(code.indexOf('const CHINESE_NAME_RULE_ERROR='), code.indexOf('function personalAccountHTML(')));
eval(code.slice(code.indexOf('const PLATFORM_ACCOUNT_PASSWORD_MIN=6;'), code.indexOf('async function loadPlatformSharedKey(')) + ';globalThis.__platform = {loadPlatformAccounts};');

(async () => {
  await __platform.loadPlatformAccounts(host);
  const row = id => {
    const marker = 'data-account-row="' + id + '"';
    const start = list.innerHTML.indexOf(marker);
    assert.notEqual(start, -1, 'row ' + id + ' missing');
    const next = list.innerHTML.indexOf('data-account-row="', start + marker.length);
    return list.innerHTML.slice(start, next === -1 ? list.innerHTML.length : next);
  };
  assert.ok(row(9).includes('alice(爱丽丝)'));
  assert.ok(row(9).includes('data-reset-account="9"'));
  assert.ok(row(9).includes('编辑'));
  const disabledRow = row(11);
  assert.ok(disabledRow.includes('data-enable-account="11"'));
  assert.ok(disabledRow.includes('启用'));
  assert.ok(!disabledRow.includes('编辑'));
  assert.ok(!disabledRow.includes('data-reset-account="11"'));
  assert.ok(!disabledRow.includes('data-disable-account'));
  assert.ok(row(1).includes('data-reset-account="1"'));
  assert.ok(!row(1).includes('data-disable-account="1"'));

  let editBtn = list.querySelectorAll('[data-reset-account]').find(b => b.dataset.resetAccount === '9');
  editBtn.onclick();
  let form = list.querySelector('[data-reset-form]');
  assert.ok(form);
  let chineseInput = form.querySelector('input[name="chineseName"]');
  let passwordInput = form.querySelector('input[name="password"]');
  let errorEl = form.querySelector('[data-reset-error]');
  const generateBtn = form.querySelector('[data-reset-generate]');
  assert.equal(chineseInput.value, '爱丽丝');
  assert.ok(passwordInput, 'local-password account shows new password field');
  assert.ok(generateBtn, 'local-password account shows random password button');
  generateBtn.onclick();
  assert.equal(passwordInput.value, 'AAAAAAAAAAAAAA');

  chineseInput.value = '张' + String.fromCharCode(0x2029) + '三';
  const beforeInvalid = apiCalls.length;
  await form.onsubmit({preventDefault() {}});
  assert.equal(apiCalls.length, beforeInvalid, 'invalid name must not call api');
  assert.ok(errorEl.textContent.includes('中文名'));
  assert.ok(errorEl.textContent.includes('1–32'));
  assert.equal(errorEl.hidden, false);
  assert.ok(chineseInput.classList.contains('is-invalid'));
  assert.equal(chineseInput.attrs['aria-invalid'], 'true');
  assert.equal(list.querySelector('[data-reset-form]'), form, 'stays editing after validation failure');

  chineseInput.value = '爱丽丝失败';
  passwordInput.value = 'newpass1';
  apiFailure = new Error('中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试');
  await form.onsubmit({preventDefault() {}});
  assert.equal(apiCalls.length, beforeInvalid + 1);
  assert.ok(errorEl.textContent.includes('中文名'));
  assert.equal(errorEl.hidden, false);
  assert.ok(chineseInput.classList.contains('is-invalid'));
  assert.equal(chineseInput.attrs['aria-invalid'], 'true');
  assert.ok(form.querySelectorAll('button').every(b => !b.disabled));
  assert.equal(list.querySelector('[data-reset-form]'), form, 'stays editing after server failure');
  assert.equal(toasts.at(-1).kind, 'err');
  assert.ok(list.innerHTML.includes('alice(爱丽丝)'), 'failed update must keep old name');

  chineseInput.value = '爱丽丝失败2';
  apiFailure = new Error('密码需为 6–72 字节');
  await form.onsubmit({preventDefault() {}});
  assert.ok(passwordInput.classList.contains('is-invalid'));
  assert.equal(passwordInput.attrs['aria-invalid'], 'true');
  assert.ok(!chineseInput.classList.contains('is-invalid'));
  assert.equal(list.querySelector('[data-reset-form]'), form);

  chineseInput.value = ' 爱丽丝新 ';
  passwordInput.value = 'newpass1';
  await form.onsubmit({preventDefault() {}});
  const putCall = apiCalls.at(-1);
  assert.equal(putCall.path, '/api/platform/accounts/9/profile');
  assert.equal(putCall.method, 'PUT');
  assert.deepEqual(JSON.parse(putCall.body), {chineseName: '爱丽丝新', password: 'newpass1'});
  assert.equal(created.hidden, false);
  assert.ok(created.innerHTML.includes('newpass1'));
  assert.equal(toasts.at(-1).message, '密码已重置');
  assert.equal(toasts.at(-1).kind, 'ok');
  assert.equal(list.querySelector('[data-reset-form]'), null);
  assert.ok(row(9).includes('alice(爱丽丝新)'));

  editBtn = list.querySelectorAll('[data-reset-account]').find(b => b.dataset.resetAccount === '10');
  editBtn.onclick();
  form = list.querySelector('[data-reset-form]');
  chineseInput = form.querySelector('input[name="chineseName"]');
  assert.equal(chineseInput.value, '');
  assert.equal(form.querySelector('input[name="password"]'), null, 'gateway-only account has no new password field');
  assert.equal(form.querySelector('[data-reset-generate]'), null, 'gateway-only account has no random password button');
  chineseInput.value = '幽灵';
  await form.onsubmit({preventDefault() {}});
  const gatewayCall = apiCalls.at(-1);
  assert.equal(gatewayCall.path, '/api/platform/accounts/10/profile');
  assert.deepEqual(JSON.parse(gatewayCall.body), {chineseName: '幽灵'});
  assert.equal(toasts.at(-1).message, '中文名已保存');
  assert.equal(toasts.at(-1).kind, 'ok');
  assert.equal(list.querySelector('[data-reset-form]'), null);
  assert.ok(row(10).includes('ghost(幽灵)'));

  editBtn = list.querySelectorAll('[data-reset-account]').find(b => b.dataset.resetAccount === '1');
  editBtn.onclick();
  form = list.querySelector('[data-reset-form]');
  chineseInput = form.querySelector('input[name="chineseName"]');
  chineseInput.value = '老板新';
  await form.onsubmit({preventDefault() {}});
  assert.deepEqual(JSON.parse(apiCalls.at(-1).body), {chineseName: '老板新'});
  assert.equal(state.currentUser.chineseName, '老板新');
  assert.equal(state.data.users.find(u => u.id === 1).chineseName, '老板新');
  assert.equal(nameEl.textContent, '老板新');
  assert.ok(popover.innerHTML.includes('老板新'));
  assert.ok(row(1).includes('owner(老板新)'));
})().catch(error => { console.error(error); process.exit(1); });
`
	cmd := exec.Command(node, "-e", script, "app/workbench.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("platform accounts behavior check failed: %v\n%s", err, out)
	}
}
