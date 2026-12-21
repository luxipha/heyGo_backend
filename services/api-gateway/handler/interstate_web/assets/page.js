(() => {
  'use strict';
  const code = document.body.dataset.code;
  if (!/^[A-Z0-9]{6,8}$/.test(code || '')) return;
  const max = Math.min(6, Math.max(0, Number(document.body.dataset.max) || 0));
  let seats = Math.min(max || 1, Math.max(1, Number(document.body.dataset.selected) || 1));
  const $ = id => document.getElementById(id);
  const modal = $('install');
  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent);
  const deepLink = () => `heygo://interstate/${code}?seats=${seats}`;
  const save = () => {
    try { localStorage.setItem('heygo.interstate.intent', JSON.stringify({code, seats, savedAt: Date.now()})); } catch (_) {}
    const address = new URL(location.href); address.searchParams.set('seats', String(seats)); history.replaceState(null, '', address);
  };
  let changedSelection = () => {};
  const update = () => {
    const label = `${seats} ${seats === 1 ? 'seat' : 'seats'}`;
    for (const id of ['cta-seats', 'saved-seats']) if ($(id)) $(id).textContent = label;
    if ($('quantity')) $('quantity').textContent = seats;
    if ($('less')) $('less').disabled = seats <= 1;
    if ($('more')) $('more').disabled = seats >= max;
    const referrer = new URLSearchParams({interstate: code, seats: String(seats)});
    if ($('store') && !ios) $('store').href = `https://play.google.com/store/apps/details?id=ng.heygo.rider&referrer=${encodeURIComponent(referrer.toString())}`;
  };
  // An explicit URL selection wins over a selection kept in this browser.
  if (!new URL(location.href).searchParams.has('seats')) {
    try { const kept = JSON.parse(localStorage.getItem('heygo.interstate.intent')); if (kept?.code === code && Date.now() - kept.savedAt < 7 * 86400000) seats = Math.min(max || 1, Math.max(1, Number(kept.seats) || 1)); } catch (_) {}
  }
  if ($('less')) $('less').onclick = () => { if (seats > 1) { seats--; changedSelection(); update(); save(); } };
  if ($('more')) $('more').onclick = () => { if (seats < max) { seats++; changedSelection(); update(); save(); } };
  const showInstall = () => { save(); update(); if (modal && !modal.open) modal.showModal(); };
  if ($('get-app')) $('get-app').onclick = showInstall;
  if ($('not-now')) $('not-now').onclick = () => modal.close();
  document.querySelector('.open-app')?.addEventListener('click', () => {
    save(); location.href = deepLink();
    // Fallback is user-visible only while the browser remains foregrounded.
    const fallback = setTimeout(() => { if (!document.hidden) showInstall(); }, 1500);
    document.addEventListener('visibilitychange', () => { if (document.hidden) clearTimeout(fallback); }, {once: true});
  });
  if (ios && $('store')) {
    $('store').hidden = true;
    $('ios-handoff').hidden = false;
    $('install-help').textContent = 'Your seat isn’t reserved yet.';
    const appleURL = document.body.dataset.iosUrl || '';
    let access = '', challenge = '', pinChallenge = '', phone = '', busy = false, savedSeats = null;
    const notice = message => { $('handoff-notice').textContent = message; $('handoff-notice').hidden = !message; };
    const controls = () => ['phone-form','otp-form','pin-form','retry-save'].flatMap(id => [...$(id).querySelectorAll('input,button'), $(id)]).filter(el => 'disabled' in el);
    const run = async action => {
      if (busy) return;
      busy = true; controls().forEach(el => el.disabled = true); notice('');
      try { await action(); } catch (error) { notice(error.message || 'Could not save this trip. Try again.'); }
      finally { busy = false; controls().forEach(el => el.disabled = false); }
    };
    const request = async (path, body, token = '') => {
      const response = await fetch(path, {method:'POST', credentials:'omit', cache:'no-store', headers:{'Content-Type':'application/json', ...(token ? {Authorization:`Bearer ${token}`} : {})}, body:JSON.stringify(body)});
      let result;
      try { result = await response.json(); } catch (_) { throw new Error('Could not connect. Try again.'); }
      if (!response.ok) {
        if (response.status === 401 && token) { access = ''; $('retry-save').hidden = true; $('phone-form').hidden = false; }
        throw new Error(result.error?.message || 'Could not save this trip. Try again.');
      }
      return result.data;
    };
    const saveVerified = async () => {
      const selected = seats;
      $('retry-save').hidden = false;
      const result = await request(`/t/${encodeURIComponent(code)}`, {seats:selected}, access);
      if (!result?.id) throw new Error('Could not save this trip. Try again.');
      savedSeats = selected;
      for (const id of ['phone-form','otp-form','pin-form','retry-save']) $(id).hidden = true;
      notice('Trip saved for up to 7 days. Use this phone number in heyGo.');
      if (/^https:\/\/apps\.apple\.com\//.test(appleURL)) { $('store').href = appleURL; $('store').textContent = 'Install from the App Store'; $('store').hidden = false; $('ios-help').hidden = true; }
      // The browser needs no lasting account session or refresh token.
      const token = access; access = '';
      fetch('/auth/logout', {method:'POST', credentials:'omit', headers:{Authorization:`Bearer ${token}`}}).catch(() => {});
      $('otp').value = ''; $('pin').value = ''; challenge = ''; pinChallenge = '';
    };
    const accept = async data => {
      if (data.requiresPin) { pinChallenge = data.challengeToken; $('otp-form').hidden = true; $('pin-form').hidden = false; $('pin').focus(); return; }
      if (!data.accessToken) throw new Error('Phone verification failed. Try again.');
      access = data.accessToken;
      $('otp-form').hidden = true; $('pin-form').hidden = true;
      await saveVerified();
    };
    const send = async () => {
      phone = $('phone').value.trim();
      const result = await request('/auth/phone/otp/request', {phone});
      challenge = result.challengeId;
      $('phone-form').hidden = true; $('otp-form').hidden = false; $('pin-form').hidden = true;
      $('otp').value = ''; notice('Enter the code sent to your phone.'); $('otp').focus();
    };
    $('phone-form').onsubmit = event => { event.preventDefault(); return run(send); };
    $('otp-form').onsubmit = event => { event.preventDefault(); return run(async () => accept(await request('/auth/phone/otp/verify', {phone,challengeId:challenge,code:$('otp').value,deviceName:'heyGo trip selection'}))); };
    $('pin-form').onsubmit = event => { event.preventDefault(); return run(async () => accept(await request('/auth/2fa/verify', {challengeToken:pinChallenge,pin:$('pin').value}))); };
    $('retry-save').onclick = () => run(saveVerified);
    $('resend').onclick = () => run(send);
    $('change-phone').onclick = () => { if (!busy) { challenge = ''; $('otp-form').hidden = true; $('phone-form').hidden = false; notice(''); } };
    changedSelection = () => {
      if (savedSeats !== null) { savedSeats = null; $('store').hidden = true; $('phone-form').hidden = false; notice('Verify your phone again to save the new seat count.'); }
    };
  }
  update();
})();
