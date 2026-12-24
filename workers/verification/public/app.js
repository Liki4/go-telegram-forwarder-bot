(() => {
  'use strict';
  // Keyboard Mini Apps have no authenticated initData. Only Telegram's
  // service message to the bot can bind this receipt to the actual sender.
  const tg = window.Telegram?.WebApp;
  const params = new URLSearchParams(location.hash.slice(1));
  const request = params.get('request');
  const zh = /^zh/i.test(navigator.language);
  const get = id => document.getElementById(id);
  const widget = get('widget'), status = get('status'), retry = get('retry');
  const reopen = zh ? '请返回机器人对话，发送 /start 重新打开验证。' : 'Return to the bot and send /start to reopen verification.';
  const failed = zh ? '验证未完成，请检查网络后重试。' : 'Could not verify. Check your connection and try again.';
  let timer, submitted = false;
  if (zh) {
    document.documentElement.lang = 'zh-CN';
    document.title = get('title').textContent = '安全验证';
    get('subtitle').textContent = '完成验证后，结果将自动发回机器人。';
    status.textContent = '正在加载验证…';
    retry.textContent = '重新验证';
  }
  retry.onclick = () => location.reload();
  tg?.ready();

  function notice(message, canRetry = true) {
    clearTimeout(timer);
    widget.hidden = true;
    widget.replaceChildren();
    status.textContent = message;
    retry.hidden = !canRetry;
  }

  async function post(path, body) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 15000);
    try {
      const res = await fetch(path, {
        method: 'POST', credentials: 'omit', redirect: 'error', signal: controller.signal,
        headers: {'Content-Type':'application/json'}, body: JSON.stringify(body),
      });
      if (res.status === 410 || res.status === 403) { notice(reopen, false); return null; }
      if (!res.ok) throw Error('Verification unavailable');
      return await res.json();
    } finally { clearTimeout(timeout); }
  }

  async function submit(token) {
    if (submitted || widget.hidden) return;
    submitted = true;
    status.textContent = zh ? '正在确认…' : 'Confirming…';
    try {
      const result = await post('/api/verify', {request, token});
      if (!result) return;
      if (typeof result.receipt !== 'string' || !result.receipt.startsWith('r1.') || result.receipt.length > 160) throw Error();
      notice(zh ? '请返回对话查看机器人确认消息。' : 'Check the bot chat for confirmation.', false);
      tg.sendData(result.receipt);
    } catch { notice(failed); }
  }

  if (!request || params.getAll('request').length !== 1 || !tg?.sendData || !params.has('tgWebAppVersion')) {
    return notice(reopen, false);
  }
  post('/api/challenge', {request}).then(challenge => {
    if (!challenge) return;
    const sdk = document.createElement('script');
    sdk.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';
    sdk.onerror = () => notice(failed);
    timer = setTimeout(() => notice(failed), 15000);
    sdk.onload = () => {
      clearTimeout(timer);
      if (widget.hidden) return;
      status.textContent = '';
      const reset = () => { if (!submitted) notice(failed); };
      try {
        window.turnstile.render(widget, {
          sitekey: challenge.sitekey, action: challenge.action, cData: challenge.cdata,
          theme: tg.colorScheme || 'auto', size: widget.clientWidth < 300 ? 'compact' : 'normal',
          language: zh ? 'zh-cn' : 'en', callback: submit, retry: 'never',
          'error-callback': reset, 'expired-callback': reset, 'timeout-callback': reset,
        });
      } catch { reset(); }
    };
    document.head.appendChild(sdk);
  }).catch(() => notice(failed));
})();
