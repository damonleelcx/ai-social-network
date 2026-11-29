// The unread count for the bell on the Suki chat.
const api = require('./api');

const ME = 3;

function clearBadge() {
  wx.removeTabBarBadge({ index: ME, fail() {} });
}

async function refresh() {
  clearBadge();
  if (!api.getToken()) return 0;
  try {
    const list = await api.notifications.list();
    return list.filter((item) => !item.read).length;
  } catch (e) {
    return 0;
  }
}

module.exports = { refresh, clearBadge };
