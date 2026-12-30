import {server} from './server.mjs';
import {createMediaProxy} from './proxy.mjs';

// Keep POST calls in process. Only registered media GETs need an HTTP listener.
export async function routeSpider(source) {
  const routes = new Map();
  const media = createMediaProxy(server);
  server.post = function(path, options, handler = options) {
    if (typeof handler !== 'function') throw Error('JS 站源路由无效：' + path);
    routes.set(path, handler);
    return this;
  };
  server.get = function(path, options, handler = options) {
    if (typeof handler !== 'function') throw Error('JS 站源路由无效：' + path);
    media.add(path, handler);
    return this;
  };
  await source.api(server);

  async function call(path, body) {
    const handler = routes.get(path);
    if (!handler) throw Error('JS 源缺少 ' + path + ' 接口');
    let sent, status = 200;
    const reply = {
      code(value) { status = value; return this; },
      status(value) { return this.code(value); },
      send(value) { sent = value; return this; }
    };
    const request = {body, server, method: 'POST', url: path, params: {}, query: {}, headers: {}};
    const result = await handler.call(server, request, reply);
    const value = result === reply || result === undefined ? sent : result;
    if (status >= 400) throw Error(value?.error || value?.msg || (typeof value === 'string' && value) || 'JS 站源请求失败 ' + status);
    return value;
  }

  return {
    init: ext => routes.has('/init') && call('/init', ext),
    home: filter => call('/home', {filter}),
    category: (id, page, filter, filters) => call('/category', {id, page: Number(page), filter, filters}),
    search: (wd, quick, page) => call('/search', {wd, quick, page: Number(page)}),
    detail: ids => call('/detail', {id: ids[0]}),
    async play(flag, id, flags) {
      await media.listen();
      let result = await call('/play', {flag, id, flags});
      if (typeof result === 'string') result = JSON.parse(result);
      // The player expects one address. CatPaw may return [label, url, ...].
      if (Array.isArray(result?.url)) {
        const url = result.url.find(value => typeof value === 'string' && /^https?:\/\//i.test(value));
        return {...result, url: url || ''};
      }
      return result;
    }
  };
}
