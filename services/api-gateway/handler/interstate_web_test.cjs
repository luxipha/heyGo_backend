const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const vm = require('node:vm');
const script = readFileSync(`${__dirname}/interstate_web/assets/page.js`, 'utf8');
function page({ios = false, query = '', kept = null, max = 2, appleURL = '', respond = async () => ({})} = {}) {
  const ids = Object.fromEntries(['install','cta-seats','saved-seats','quantity','less','more','store','get-app','not-now','ios-help','install-help','ios-handoff','phone-form','otp-form','pin-form','retry-save','handoff-notice','phone','otp','pin','resend','change-phone'].map(id => [id, {value:'', disabled:false, hidden: false, open: false, querySelectorAll() {return [];}, focus() {}, showModal() {this.open = true;}, close() {this.open = false;}}]));
  const storage = new Map(kept ? [['heygo.interstate.intent', JSON.stringify(kept)]] : []);
  const location = {href: `https://heygo.ng/t/TUN23A${query}`};
  const document = {body: {dataset: {code:'TUN23A',selected:'1',max:String(max),iosUrl:appleURL}}, getElementById: id => ids[id], querySelector: () => ({addEventListener() {}})};
  const calls = [];
  const fetch = async (path, options) => { calls.push({path,...options}); const data = await respond(path, options); return {ok:!data.error, status:data.error ? 400 : 200, json:async () => data.error ? data : {data}}; };
  vm.runInNewContext(script, {fetch,document, navigator: {userAgent: ios ? 'iPhone' : 'Android'}, URL, URLSearchParams, location, history: {replaceState: (_,__,url) => location.href = String(url)}, localStorage: {getItem: k => storage.get(k), setItem: (k,v) => storage.set(k,v)}, setTimeout, clearTimeout});
  return {ids,storage,location,calls};
}
test('seat selector clamps capacity and carries exact choice to Google Play', () => {
  const {ids,location,storage} = page();
  assert.equal(ids.less.disabled,true);
  ids.more.onclick(); ids.more.onclick();
  assert.equal(ids.quantity.textContent,2);
  assert.equal(ids.more.disabled,true);
  assert.equal(new URL(ids.store.href).searchParams.get('referrer'),'interstate=TUN23A&seats=2');
  assert.equal(new URL(location.href).searchParams.get('seats'),'2');
  ids['get-app'].onclick();
  assert.equal(ids.install.open,true);
  assert.equal(JSON.parse(storage.get('heygo.interstate.intent')).seats,2);
  ids['not-now'].onclick(); assert.equal(ids.install.open,false);
});
test('browser return restores only the same recent trip selection', () => {
  const kept = {code:'TUN23A',seats:2,savedAt:Date.now()};
  assert.equal(page({kept}).ids.quantity.textContent,2);
  assert.equal(page({kept:{...kept,code:'OTHER1'}}).ids.quantity.textContent,1);
  assert.equal(page({kept:{...kept,savedAt:0}}).ids.quantity.textContent,1);
});
test('explicit selection takes precedence over browser history', () => {
  assert.equal(page({query:'?seats=1',kept:{code:'TUN23A',seats:2,savedAt:Date.now()}}).ids.quantity.textContent,1);
});
test('iPhone offers verified phone saving without a Google Play button', () => {
  const {ids} = page({ios:true});
  assert.equal(ids.store.hidden,true);
  assert.equal(ids['ios-help'].hidden,false);
  assert.equal(ids['ios-handoff'].hidden,false);
  assert.match(ids['install-help'].textContent,/isn’t reserved/);
});

const event = {preventDefault() {}};
test('iPhone saves only after OTP, sends only selected seats and clears browser session', async () => {
  const {ids,calls,storage} = page({ios:true, respond:async path => {
    if (path.endsWith('/request')) return {challengeId:'challenge-1'};
    if (path.endsWith('/verify')) return {accessToken:'access-1',refreshToken:'never-store'};
    if (path === '/t/TUN23A') return {id:'selection-1'};
    return {};
  }});
  ids.more.onclick(); ids.phone.value='+2348012345678';
  await ids['phone-form'].onsubmit(event);
  assert.equal(calls.filter(c=>c.path==='/t/TUN23A').length,0);
  ids.otp.value='123456'; await ids['otp-form'].onsubmit(event);
  const saved = calls.find(c=>c.path==='/t/TUN23A');
  assert.deepEqual(JSON.parse(saved.body),{seats:2});
  assert.equal(saved.headers.Authorization,'Bearer access-1');
  assert.match(ids['handoff-notice'].textContent,/Trip saved/);
  assert.equal(ids.store.hidden,true); // No App Store listing yet.
  assert.equal(ids.otp.value,'');
  assert.equal(calls.at(-1).path,'/auth/logout');
  assert.ok(![...storage.values()].join('').includes('access-1'));
  assert.ok(![...storage.values()].join('').includes('+234'));
});
test('failed OTP never saves a trip or reveals an install button', async () => {
  const {ids,calls} = page({ios:true, respond:async path => path.endsWith('/request') ? {challengeId:'c'} : {error:{message:'The sign-in code is invalid or expired'}}});
  ids.phone.value='+2348012345678'; await ids['phone-form'].onsubmit(event);
  ids.otp.value='000000'; await ids['otp-form'].onsubmit(event);
  assert.equal(calls.filter(c=>c.path==='/t/TUN23A').length,0);
  assert.equal(ids.store.hidden,true);
  assert.match(ids['handoff-notice'].textContent,/invalid or expired/);
});
test('security PIN is completed before saving and App Store appears only after success', async () => {
  const {ids,calls} = page({ios:true,appleURL:'https://apps.apple.com/app/id123',respond:async path => {
    if (path.endsWith('/request')) return {challengeId:'c'};
    if (path==='/auth/phone/otp/verify') return {requiresPin:true,challengeToken:'pin-challenge'};
    if (path==='/auth/2fa/verify') return {accessToken:'access-1'};
    return {id:'selection-1'};
  }});
  ids.phone.value='+2348012345678'; await ids['phone-form'].onsubmit(event);
  ids.otp.value='123456'; await ids['otp-form'].onsubmit(event);
  assert.equal(ids['pin-form'].hidden,false);
  assert.equal(calls.filter(c=>c.path==='/t/TUN23A').length,0);
  ids.pin.value='1234'; await ids['pin-form'].onsubmit(event);
  assert.equal(ids.store.hidden,false);
  assert.equal(ids.store.href,'https://apps.apple.com/app/id123');
  ids.more.onclick();
  assert.equal(ids.store.hidden,true);
  assert.match(ids['handoff-notice'].textContent,/new seat count/);
});
test('failed save retains a retry instead of claiming success', async () => {
  let failed=true;
  const {ids} = page({ios:true,respond:async path => {
    if (path.endsWith('/request')) return {challengeId:'c'};
    if (path.endsWith('/verify')) return {accessToken:'access-1'};
    if (path==='/t/TUN23A' && failed) return {error:{message:'Refresh the trip.'}};
    return {id:'selection-1'};
  }});
  ids.phone.value='+2348012345678'; await ids['phone-form'].onsubmit(event);
  ids.otp.value='123456'; await ids['otp-form'].onsubmit(event);
  assert.match(ids['handoff-notice'].textContent,/Refresh the trip/);
  assert.equal(ids['retry-save'].hidden,false);
  failed=false; await ids['retry-save'].onclick();
  assert.match(ids['handoff-notice'].textContent,/Trip saved/);
});
