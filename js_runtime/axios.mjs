// Minimal Axios API for standalone sources without their own node_modules.
// Use Node's HTTP clients so per-source httpAgent / httpsAgent settings apply.
import http from 'node:http';
import https from 'node:https';
import {pipeline} from 'node:stream/promises';
import {createBrotliDecompress, createUnzip} from 'node:zlib';

async function request(config) {
  let url = new URL(config.url, config.baseURL);
  for (const [key, value] of Object.entries(config.params ?? {})) {
    if (value != null) url.searchParams.append(key, value);
  }
  const headers = new Headers(config.headers);
  if (!headers.has('accept')) headers.set('accept', 'application/json, text/plain, */*');
  if (!headers.has('accept-encoding')) headers.set('accept-encoding', 'gzip, deflate, br');
  let body = config.data;
  if (body != null && typeof body === 'object' && !ArrayBuffer.isView(body)) {
    body = JSON.stringify(body);
    if (!headers.has('content-type')) headers.set('content-type', 'application/json');
  }
  const signal = config.timeout > 0 ? AbortSignal.timeout(config.timeout) : config.signal;
  const method = (config.method || 'GET').toUpperCase();
  const maxRedirects = config.maxRedirects ?? 5;
  for (let redirects = 0; ; redirects++) {
    const secure = url.protocol === 'https:';
    const res = await new Promise((resolve, reject) => {
      const req = (secure ? https : http).request(url, {
        method, headers: Object.fromEntries(headers), signal,
        agent: secure ? config.httpsAgent : config.httpAgent
      }, resolve);
      req.on('error', reject);
      req.end(body);
    });
    const status = res.statusCode;
    if (method === 'GET' && maxRedirects && res.headers.location && [301,302,303,307,308].includes(status)) {
      res.destroy();
      if (redirects >= maxRedirects) throw Error('Too many redirects');
      const next = new URL(res.headers.location, url);
      if (next.origin !== url.origin) {
        for (const key of ['authorization', 'cookie', 'proxy-authorization', 'host']) headers.delete(key);
      }
      url = next;
      continue;
    }

    const streams = [res];
    if (config.decompress !== false) {
      const encoding = res.headers['content-encoding'];
      if (encoding === 'br') streams.push(createBrotliDecompress());
      if (encoding === 'gzip' || encoding === 'deflate') streams.push(createUnzip());
    }
    const chunks = [];
    let size = 0;
    await pipeline(...streams, async function (stream) {
      for await (const chunk of stream) {
        size += chunk.length;
        if (config.maxContentLength >= 0 && size > config.maxContentLength) {
          throw Error('maxContentLength exceeded');
        }
        chunks.push(chunk);
      }
    }, {signal});
    let data = Buffer.concat(chunks, size);
    if (config.responseType !== 'arraybuffer') {
      data = data.toString(config.responseEncoding || 'utf8').replace(/^\uFEFF/, '');
      if (data && (!config.responseType || config.responseType === 'json')) {
        try { data = JSON.parse(data); } catch { /* Axios also accepts plain text. */ }
      }
    }
    const response = {data, status, statusText: res.statusMessage, headers: res.headers, config};
    const {validateStatus = code => code >= 200 && code < 300} = config;
    if (validateStatus && !validateStatus(status)) {
      throw Object.assign(Error('Request failed with status code ' + status), {response});
    }
    return response;
  }
}

function create(defaults = {}) {
  const client = (url, options) => {
    const config = typeof url === 'string' ? {...options, url} : url;
    return request({...defaults, ...config, headers: {...defaults.headers, ...config.headers}});
  };
  client.create = create;
  client.request = client;
  client.get = (url, options) => client(url, {...options, method: 'GET'});
  client.post = (url, data, options) => client(url, {...options, method: 'POST', data});
  return client;
}

export default create();
