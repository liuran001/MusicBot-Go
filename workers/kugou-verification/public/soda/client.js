// Runs the official second verification component. It expects to live on
// api.qishui.com; here its /passport requests go to this Worker instead, and the
// Bot sends them on with the cookies of the scanned session.
(() => {
  const base = location.pathname.replace(/\/$/, '');
  const glue = 'https://lf-headquarters-speed.yhgfb-cn-static.com/obj/rc-client-security/web/glue/1.0.0.36/sdk-glue.js';
  const scriptHosts = ['qishui.com', 'zijieapi.com', 'yhgfb-cn-static.com', 'bytescm.com', 'bytegoofy.com'];
  const note = document.getElementById('note');

  const say = (text, retry) => {
    note.textContent = text;
    if (!retry) return;
    const button = document.createElement('button');
    button.textContent = '重新验证';
    button.onclick = () => location.reload();
    note.append(document.createElement('br'), button);
  };

  const load = url => new Promise((resolve, reject) => {
    const script = document.createElement('script');
    const timer = setTimeout(() => reject(new Error('加载超时')), 20000);
    script.charset = 'utf-8';
    script.src = url;
    script.onload = () => { clearTimeout(timer); resolve(); };
    script.onerror = () => { clearTimeout(timer); reject(new Error('加载失败')); };
    document.head.append(script);
  });

  // The component still gets its chance when the security SDK cannot be loaded.
  const startSdk = async () => {
    try {
      await load(glue);
      window._SdkGlueInit({
        self: { aid: 386088, pageId: 24554 },
        bdms: { aid: 386088, paths: ['/passport'] },
      });
      for (let i = 0; i < 100; i++) {
        if (window.bdms && typeof window.bdms.init === 'function') return;
        await new Promise(resolve => setTimeout(resolve, 50));
      }
    } catch {}
  };

  const finish = async () => {
    for (let attempt = 0; attempt < 5; attempt++) {
      try {
        const response = await fetch(`${base}/done`, { method: 'POST' });
        if (response.ok) return say('验证完成，请回到 Telegram 查看登录结果。');
        if (response.status === 410) break;
      } catch {}
      await new Promise(resolve => setTimeout(resolve, 1000));
    }
    say('验证已完成，但没能通知机器人，请重新扫码登录。');
  };

  const run = async () => {
    let config;
    try {
      const response = await fetch(`${base}/state`, { cache: 'no-store' });
      if (response.status === 410 || response.status === 404) return say('链接已失效，请回到 Telegram 重新扫码。');
      if (!response.ok) throw new Error();
      const state = await response.json();
      if (state.status === 'done') return say('验证已完成，请回到 Telegram 查看登录结果。');
      config = state.config;
    } catch { return say('加载失败，请检查网络', true); }

    const decision = config.decision;
    const events = decision.event_params || {};
    let url;
    try { url = new URL(decision.url); } catch {}
    if (!url || url.protocol !== 'https:' || url.port || url.username ||
        !scriptHosts.some(host => url.hostname === host || url.hostname.endsWith('.' + host))) {
      return say('汽水音乐返回了暂不支持的验证方式，请稍后重新扫码。');
    }
    url.searchParams.set('aid', '386088');
    url.searchParams.set('verify_reason', events.verify_reason || '');
    url.searchParams.set('verify_scene', events.verify_scene || '');

    window.ucSecondVerifyReact = window.React;
    window.ucSecondVerifyReactDom = window.ReactDOM;
    window.$$account_verify_portrait_id = config.portrait;
    try {
      await startSdk();
      await load(url.href);
      if (typeof window.ucWebSecondVerify !== 'function') throw new Error('组件不可用');
      const now = Date.now();
      const device = { did: config.device_id, iid: config.install_id };
      note.textContent = '';
      window.ucWebSecondVerify({
        ...decision,
        aid: 386088,
        ...device,
        generalParams: {
          ...device,
          device_id: config.device_id,
          install_id: config.install_id,
          device_platform: 'PC',
          version_code: '3.7.0',
        },
        newSecondVerifyWebOptions: { host: location.origin + base, verifyAppName: '汽水音乐' },
        verify_portrait_id: config.portrait,
        monitorTime: { startTime: now, scriptLoadStartTime: now, scriptLoadEndTime: now, renderStartTime: now },
        fun: 'verify',
        uc_account_verify_version: '1.0.29',
        verifyFinishCallback: result => {
          if (result && result.status === true) {
            say('验证完成，正在通知机器人…');
            finish();
          } else {
            say('验证没有完成', true);
          }
        },
      });
    } catch (error) {
      say('官方安全验证' + (error && error.message ? error.message : '加载失败') + '，请检查网络', true);
    }
  };
  run();
})();
