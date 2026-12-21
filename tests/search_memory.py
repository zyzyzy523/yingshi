"""macOS/Linux integration benchmark. Run with Python 3 and a built Go host.
Only uses local, generated Python sources and loopback. No real subscription.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
SOURCE = """
import time
import requests, bs4, pyquery
class Spider:
    def init(self, ext):
        self.name = ext["name"]
        self.slow_count = ext["slow_count"]
    def searchContent(self, key, quick, page):
        slow = key == 'slow' or (key == 'mixed' and int(self.name[3:]) < self.slow_count)
        time.sleep(4 if slow else 0.25)
        return {'list':[{'vod_id':self.name+'-'+str(i),'vod_name':key+str(i),
                'vod_remarks':'样片','vod_content':'剧情简介'*128} for i in range(20)],'pagecount':2}
    def detailContent(self, ids):
        return {'list':[{'vod_id':ids[0],'vod_name':self.name}]}
"""

def run(args, work):
    entries = {}
    for i in range(args.sources):
        key = f'src{i:02d}'
        (work / (key+'.py')).write_text(SOURCE, encoding='utf8')
        entries[key] = dict(key=key,name=key,type='python',path=key+'.py',
                            ext={'name':key, 'slow_count':args.mixed})
    (work / 'web_sources.json').write_text(json.dumps(dict(sources=list(entries.values()),parsers=[])))
    env = dict(os.environ, HOME=str(work), TVBOX_DATA_DIR=str(work), TVBOX_PORT='0',
               TVBOX_DESKTOP_MANAGED='1', TVBOX_DESKTOP='0', YINGSHI_RESOURCE_ROOT=str(ROOT),
               YINGSHI_PYTHON=str(args.python.resolve()))
    proc = subprocess.Popen([str(args.host.resolve())], stdin=subprocess.PIPE,stdout=subprocess.PIPE,env=env)
    stop = threading.Event()
    samples = []
    def rss():
        output = subprocess.check_output(['ps','-axo','pid=,ppid=,rss='], text=True)
        rows = [list(map(int,line.split())) for line in output.splitlines() if line.strip()]
        children = [s for pid,ppid,s in rows if ppid==proc.pid]
        parent = sum(s for pid,ppid,s in rows if pid==proc.pid)
        return len(children), round((parent+sum(children))/1024,1)
    def monitor():
        while not stop.is_set():
            samples.append(rss())
            stop.wait(0.05)
    thread = threading.Thread(target=monitor,daemon=True)
    try:
        base = 'http://127.0.0.1:'+str(int(proc.stdout.readline()))
        opener=urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with opener.open(base+'/api/config',timeout=10) as r:
            token=json.load(r)['token']
        def call(path, **data):
            req = urllib.request.Request(base+'/api/'+path,json.dumps(data).encode(),
                {'Content-Type':'application/json','X-TVBox-Token':token})
            return opener.open(req,timeout=60)
        print('sources',args.sources,'baseline (children, RSS MiB)',rss(),flush=True)
        thread.start()
        keywords = ['mixed'] if args.mixed else ['cold','new-keyword']
        for keyword in keywords:
            begin=len(samples)
            started=time.monotonic()
            seen=set()
            received=0
            if args.cancel and keyword == 'new-keyword':
                # Disconnect before any slow replies and immediately issue a new query.
                with call('search',keyword='slow',pg=1,sources=list(entries),cards=True):
                    time.sleep(0.25)
                started=time.monotonic()
            with call('search',keyword=keyword,pg=1,sources=list(entries),cards=True) as r:
                for line in r:
                    if not line.strip():continue
                    received+=len(line)
                    event=json.loads(line)
                    if not seen:first=time.monotonic()-started
                    key=event['source']
                    assert key not in seen, key
                    items=event['result']['list']
                    assert len(items)==20 and all(item['vod_id']==f'{key}-{i}' and item['vod_name']==keyword+str(i) for i,item in enumerate(items))
                    if args.mixed and not seen:
                        assert int(key[3:])>=args.mixed,'later fast source was blocked'
                    seen.add(key)
            elapsed=time.monotonic()-started
            assert seen==set(entries)
            end=rss()
            batch=samples[begin:]+[end]
            print(keyword,dict(first_ms=round(first*1000),all_ms=round(elapsed*1000),
                peak_children=max(s[0] for s in batch),peak_mib=max(s[1] for s in batch),
                end=end,results=len(seen)*20,bytes=received),flush=True)
        if args.idle:
            time.sleep(args.idle)
            print('idle',args.idle,rss(),flush=True)
        with call('query',source='src00',action='detail',params={'id':'src00-0'}) as r:
            assert json.load(r)['list'][0]['vod_name']=='src00'
    finally:
        stop.set()
        if thread.is_alive():thread.join()
        proc.stdin.close()
        try:proc.wait(12)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
        assert proc.returncode==0

if __name__=='__main__':
    parser=argparse.ArgumentParser()
    bundle=ROOT/'build/macos/好看视频.app/Contents'
    parser.add_argument('host',type=Path)
    parser.add_argument('--python',type=Path,default=bundle/'Resources/runtime/python/bin/python3')
    parser.add_argument('--sources',type=int,default=24)
    parser.add_argument('--mixed',type=int,nargs='?',const=8,default=0,help='first N sources take 4 seconds')
    parser.add_argument('--cancel',action='store_true',help='abort a slow search before the second keyword')
    parser.add_argument('--idle',type=int,default=3)
    options=parser.parse_args()
    if options.sources < 1 or not 0 <= options.mixed < options.sources:
        parser.error('at least one fast source is required')
    with tempfile.TemporaryDirectory() as temp:
        run(options,Path(temp))
