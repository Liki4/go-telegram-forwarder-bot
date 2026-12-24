(() => {
  'use strict';
  const tg = window.Telegram?.WebApp;
  const lang = tg?.initDataUnsafe?.user?.language_code || navigator.language;
  const zh = /^zh/i.test(lang);
  const select = id => document.getElementById(id);
  const widget = select('widget'), status = select('status'), retry = select('retry');
  const session = new URLSearchParams(location.search).get('s');
  const failed = zh ? '验证未完成。请检查网络并重试。' : 'Could not verify. Check your connection and try again.';
  const reopen = zh ? '请使用发送消息的账号，从 Telegram 对话中重新打开验证。' : 'Reopen verification in Telegram with the account that sent the message.';
  let timer, submitted = false;
  if (zh) {
    document.documentElement.lang = 'zh-CN';
    document.title = select('title').textContent = '安全验证';
    select('subtitle').textContent = '为减少垃圾消息，首次联系请先完成人机验证。';
    status.textContent = '正在加载验证…';
    retry.textContent = '重新验证';
  }
  tg?.ready();
  retry.onclick = () => location.reload();

  function notice(message, canRetry = true) {
    clearTimeout(timer);
    widget.hidden = true;
    widget.replaceChildren();
    status.textContent = message;
    retry.hidden = !canRetry;
  }

  async function submit(token) {
    if (submitted || widget.hidden) return;
    submitted = true;
    status.textContent = zh ? '正在确认…' : 'Confirming…';
    const controller = new AbortController();
    timer = setTimeout(() => controller.abort(), 15000);
    try {
      const res = await fetch('/verify?s=' + encodeURIComponent(session), {
        method: 'POST', headers: {'Content-Type':'application/json'}, signal: controller.signal,
        body: JSON.stringify({initData: tg.initData, token})
      });
      if (res.status === 410) return notice(zh ? '验证链接已失效。请返回对话查看状态或重新发送消息。' : 'This link is no longer active. Return to the chat to check your status or send a new message.', false);
      if (res.status === 403) return notice(reopen, false);
      if (res.status !== 204) return notice(failed);
      document.body.classList.add('done');
      select('title').textContent = zh ? '验证成功' : 'Verified';
      select('subtitle').textContent = zh ? '现在可以返回对话继续发送消息。' : 'You can return to your chat now.';
      notice('', false);
      setTimeout(() => tg.close(), 1100);
    } catch { notice(failed); }
    finally { clearTimeout(timer); }
  }

  if (!tg?.initData) return notice(reopen, false);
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
        sitekey: widget.dataset.sitekey, action: widget.dataset.action, cData: session,
        theme: tg.colorScheme || 'auto', size: widget.clientWidth < 300 ? 'compact' : 'normal',
        language: zh ? 'zh-cn' : 'en', callback: submit, retry: 'never',
        'error-callback': reset, 'expired-callback': reset, 'timeout-callback': reset
      });
    } catch { reset(); }
  };
  document.head.appendChild(sdk);
})();
