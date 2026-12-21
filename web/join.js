'use strict';
(async () => {
  const ticket = location.hash.slice(1);
  history.replaceState(null, '', '/join');
  const status = document.getElementById('joinStatus');
  try {
    if (!/^[A-Za-z0-9_-]{43}$/.test(ticket)) throw Error('二维码链接无效，请在电脑高级设置中刷新后重新扫码。');
    const response = await fetch('/api/pair', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({ticket}), credentials: 'same-origin'
    });
    if (!response.ok) throw Error('二维码已使用或已过期，请在电脑高级设置中刷新后重新扫码。');
    location.replace('/');
  } catch (error) {
    status.textContent = error instanceof TypeError ? '连接电脑失败，请确认手机与电脑在同一 Wi-Fi 后重新扫码。' : error.message;
    document.getElementById('joinLogin').hidden = false;
  }
})();
