// CatPaw sources register POST handlers once, keeping caches in their closures.
// Invoke them in process without opening a port or starting a Fastify server.
export async function routeSpider(source) {
  const routes = new Map();
  const fastify = {
    post(path, options, handler = options) {
      if (typeof handler !== 'function') throw Error('JS 站源路由无效：' + path);
      routes.set(path, handler);
      return this;
    }
  };
  await source.api(fastify);

  async function call(path, body) {
    const handler = routes.get(path);
    if (!handler) throw Error('JS 源缺少 ' + path + ' 接口');
    let sent;
    const reply = {send(value) { sent = value; return this; }};
    const result = await handler.call(fastify, {body}, reply);
    return result === reply || result === undefined ? sent : result;
  }

  return {
    init: ext => routes.has('/init') && call('/init', ext),
    home: filter => call('/home', {filter}),
    category: (id, page, filter, filters) => call('/category', {id, page: Number(page), filter, filters}),
    search: (wd, quick, page) => call('/search', {wd, quick, page: Number(page)}),
    detail: ids => call('/detail', {id: ids[0]}),
    async play(flag, id, flags) {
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
