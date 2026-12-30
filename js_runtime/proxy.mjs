import {randomBytes} from 'node:crypto';
import {once} from 'node:events';
import {createServer} from 'node:http';
import {pipeline} from 'node:stream/promises';

function match(pattern, segments) {
  if (pattern.length !== segments.length) return;
  const params = Object.create(null);
  for (const [index, part] of pattern.entries()) {
    const value = segments[index];
    if (part.startsWith(':')) {
      if (!value) return;
      params[part.slice(1)] = decodeURIComponent(value);
    } else if (part !== value) return;
  }
  return params;
}

// The player can seek while a source is handling other calls. Stream media
// directly to HTTP, never through the host's JSON lines protocol.
async function serve(handler, request, response) {
  let sent;
  const reply = {
    raw: response,
    code(status) { response.statusCode = status; return this; },
    status(value) { return this.code(value); },
    header(key, value) { response.setHeader(key, value); return this; },
    headers(values) {
      for (const [key, value] of Object.entries(values)) this.header(key, value);
      return this;
    },
    type(value) { return this.header('Content-Type', value); },
    redirect(location, status = 302) { return this.code(status).header('Location', location).send(); },
    send(value) { sent = value; return this; }
  };
  const result = await handler.call(request.server, request, reply);
  if (response.writableEnded) return;
  const body = result === undefined || result === reply ? sent : result;
  if (body?.pipe) return pipeline(body, response);
  if (body == null || typeof body === 'string' || body instanceof Uint8Array) return response.end(body);
  if (!response.hasHeader('Content-Type')) reply.type('application/json; charset=utf-8');
  response.end(JSON.stringify(body));
}

export function createMediaProxy(server) {
  const routes = [];
  let address;
  server.prefix = '/catpaw/' + randomBytes(16).toString('hex');
  server.address = () => address;

  async function dispatch(raw, response) {
    const url = new URL(raw.url, 'http://127.0.0.1');
    if (['GET', 'HEAD'].includes(raw.method) && url.pathname.startsWith(server.prefix + '/')) {
      const segments = url.pathname.slice(server.prefix.length).split('/');
      for (const {pattern, handler} of routes) {
        const params = match(pattern, segments);
        if (params) {
          return serve(handler, {
            server, params, raw, headers: raw.headers, method: raw.method, url: raw.url,
            query: Object.fromEntries(url.searchParams), protocol: 'http', socket: raw.socket
          }, response);
        }
      }
    }
    response.writeHead(404).end();
  }

  return {
    add(path, handler) {
      if (/^\/(proxy|media)\//.test(path)) routes.push({pattern: path.split('/'), handler});
    },
    async listen() {
      if (address || !routes.length) return;
      const listener = createServer((req, res) => {
        dispatch(req, res).catch(error => {
          if (res.headersSent) res.destroy();
          else res.writeHead(error instanceof URIError ? 400 : 502).end();
        });
      });
      listener.listen(0, '127.0.0.1');
      await once(listener, 'listening');
      listener.unref();
      const {port} = listener.address();
      address = {port, url: 'http://127.0.0.1:' + port};
    }
  };
}
