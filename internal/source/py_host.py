"""Persistent Python CatVod adapter. Source code is trusted local code."""
import base64
import importlib.util
import json
import os
import secrets
import sys
import threading
import time
from urllib.parse import urlsplit

# The JSON line protocol must own stdout. User sources commonly call print(),
# which would otherwise corrupt replies, so fd 1 is redirected to stderr and
# the protocol keeps a private duplicate.
_protocol_fd = os.dup(1)
os.dup2(2, 1)
# Source data may contain lone surrogates (e.g. undecodable file names);
# replace them instead of failing the whole reply.
_protocol = os.fdopen(_protocol_fd, 'w', encoding='utf-8', buffering=1, errors='replace')
sys.stdout = sys.stderr
# The host always speaks UTF-8; without this Windows pipes default to the
# ANSI code page and Chinese keywords would arrive garbled.
try:
    sys.stdin.reconfigure(encoding='utf-8', errors='replace')
except (AttributeError, ValueError):
    pass


def output(value):
    _protocol.write(json.dumps(value, ensure_ascii=False, default=str) + '\n')
    _protocol.flush()


class IncompleteSourceResponse(RuntimeError):
    pass


def incomplete_response(error):
    # requests and urllib3 may wrap IncompleteRead or include its repr in
    # another exception. Import http.client only on an error path.
    from http.client import IncompleteRead

    pending = [error]
    visited = set()
    while pending:
        cause = pending.pop()
        if cause is None or id(cause) in visited:
            continue
        visited.add(id(cause))
        message = str(cause)
        if (isinstance(cause, IncompleteRead) or 'IncompleteRead(' in message
                or 'Response ended prematurely' in message):
            return True
        pending.extend((cause.__cause__, cause.__context__))
        pending.extend(arg for arg in cause.args if isinstance(arg, BaseException))
    return False


def retry_source_read(action, *args):
    for delay in (0.2, 0.45, None):
        try:
            return action(*args)
        except Exception as error:
            if not incomplete_response(error):
                raise
            if delay is None:
                raise IncompleteSourceResponse('站源响应未接收完整，已自动重试，请稍后刷新') from error
            time.sleep(delay)


def load(path, ext):
    spec = importlib.util.spec_from_file_location('tvbox_' + secrets.token_hex(6), path)
    module = importlib.util.module_from_spec(spec)
    # Recompile the main source on each launch. It can contain account
    # settings and may be replaced twice in the same timestamp interval.
    code = spec.loader.source_to_code(spec.loader.get_data(path), path)
    exec(code, module.__dict__)
    spider = module.Spider()
    if all(hasattr(module, key) for key in ('BK_URL_TTL', 'PLAYLIST_WINDOW', 'SWR_TTL')) \
            and getattr(spider, 'getName', lambda: '')() == 'ApTV':
        # Upstream tickets request atime=120; refresh well before that deadline.
        module.BK_URL_TTL = min(module.BK_URL_TTL, 90)
        module.PLAYLIST_WINDOW = min(module.PLAYLIST_WINDOW, 3)
        module.SWR_TTL = min(module.SWR_TTL, 5)
    spider.init(ext)
    return spider


spider = None
load_error = None
lock = threading.RLock()
_card_fields = ('vod_id', 'vod_name', 'vod_pic', 'vod_remarks', 'vod_actor',
                'vod_year', 'vod_area', 'type_name')


def get_spider():
    global spider, load_error
    if load_error is not None:
        raise RuntimeError(load_error)
    if spider is None:
        try:
            spider = retry_source_read(load, sys.argv[1], json.loads(sys.argv[2] or '{}'))
        except IncompleteSourceResponse:
            # The next request may succeed once the upstream has recovered.
            raise
        except Exception as error:
            load_error = str(error)
            raise
    return spider


def call(action, params):
    with lock:
        spider = get_spider()
        if action == 'home':
            result = retry_source_read(spider.homeContent, True)
            if not result.get('list') and callable(getattr(spider, 'homeVideoContent', None)):
                try:
                    result.update(retry_source_read(spider.homeVideoContent))
                except Exception as error:  # noqa: BLE001
                    result['msg'] = '推荐加载失败：' + str(error) + '；仍可选择分类或其他站源'
            return result
        if action == 'category':
            return retry_source_read(spider.categoryContent, params['tid'], str(params.get('pg', 1)),
                                     True, params.get('extend', {}))
        if action == 'search':
            data = retry_source_read(spider.searchContent, params['keyword'], False, str(params.get('pg', 1)))
            # The search grid opens details separately. Do not serialize full
            # episode lists or descriptions across IPC for every poster.
            if params.get('cards') and isinstance(data, dict) and isinstance(data.get('list'), (list, tuple)):
                return {'pagecount': data.get('pagecount'), 'msg': data.get('msg'),
                        'list': [{k: item[k] for k in _card_fields if k in item}
                                 for item in data['list'] if isinstance(item, dict)]}
            return data
        if action == 'detail':
            return retry_source_read(spider.detailContent, [params['id']])
        if action == 'play':
            result = spider.playerContent(params.get('flag', ''), params['id'], [])
            if isinstance(result, dict) and not result.get('url'):
                candidate = params['id']
                if getattr(spider, 'getName', lambda: '')() == '影探聚合' and callable(getattr(spider, '_decode', None)):
                    try:
                        tag, real, _ = spider._decode(candidate, params.get('flag', ''))
                        if tag == 'yt':
                            candidate = real
                    except Exception:  # noqa: BLE001
                        pass
                if isinstance(candidate, str):
                    parts = urlsplit(candidate)
                    host = (parts.hostname or '').lower()
                    if parts.scheme in ('http', 'https') and any(
                            host == name or host.endswith('.' + name)
                            for name in ('qq.com', 'iqiyi.com', 'youku.com', 'mgtv.com', 'bilibili.com')):
                        result = {**result, '_fallback_url': candidate}
            return result
        if action == 'proxy':
            handler = getattr(spider, 'localProxy', None) or getattr(spider, 'proxy', None)
            if not callable(handler):
                raise ValueError('该站源不支持本机代理')
            result = handler(params)
            if isinstance(result, (list, tuple)) and len(result) >= 3 and isinstance(result[2], (bytes, bytearray)):
                result = list(result)
                result[2] = {'base64': base64.b64encode(bytes(result[2])).decode()}
            return result
        raise ValueError('未知操作')


for line in sys.stdin:
    if not line.strip():
        continue
    try:
        request = json.loads(line)
        output({'result': call(request['action'], request.get('params') or {})})
    except Exception as error:  # noqa: BLE001
        output({'error': str(error)})
