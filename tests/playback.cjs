// Run with Node 18+, playwright-core, Chrome, Python and FFmpeg.
// The child server, its configuration, history and downloads live in a temporary directory.
'use strict';
const { chromium } = require('playwright-core');
const { spawn, execFileSync } = require('node:child_process');
const { once } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const assert = require('node:assert/strict');
const root = path.resolve(__dirname, '..');
const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'yingshi-test-'));
const file = name => path.join(temp, name);
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
let blockDownloadSegment = false;
let missingAttempts = 0;
let seekGate;
const restartPrefix = 64 * 1024;
const restartRanges = [];
const restartRequests = [];
const media = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://localhost');
  const name = url.pathname.slice(1);
  await delay(180);
  if (seekGate && /^hevc[2-9]\d*\.ts$/.test(name)) await seekGate;
  if(res.destroyed)return;
  const fault = url.searchParams.get('fault');
  if (name.endsWith('.ts') && (fault === 'always' || (fault === 'once' && !missingAttempts++) ||
      (fault === 'later' && name === 'test2.ts'))) {
    res.writeHead(404).end();
    return;
  }
  if (blockDownloadSegment && name === 'test1.ts') {
    res.writeHead(502).end();
    return;
  }
  if (!/^(?:test|hevc)(?:\.mp4|\.m3u8|\d+\.ts)$/.test(name) || !fs.existsSync(file(name))) {
    res.writeHead(404).end();
    return;
  }
  let data = fs.readFileSync(file(name));
  if (url.searchParams.has('restart')) restartRequests.push([url.pathname+url.search, req.headers.range || null]);
  if (url.searchParams.has('restart')) {
    res.setHeader('ETag','"restart-fixture"');
    if(!req.headers.range){
      res.setHeader('Content-Length',data.length);
      res.write(data.subarray(0,restartPrefix));
      return;
    }
    restartRanges.push(req.headers.range);
  }
  const range = /^bytes=(\d+)-(\d*)/.exec(req.headers.range);
  if (range) {
    const start = Number(range[1]), end = Math.min(data.length - 1, Number(range[2] || data.length - 1));
    res.statusCode = 206;
    res.setHeader('Content-Range', `bytes ${start}-${end}/${data.length}`);
    data = data.subarray(start, end + 1);
  }
  res.setHeader('Content-Type', {'.mp4':'video/mp4','.ts':'video/mp2t','.m3u8':'application/vnd.apple.mpegurl'}[path.extname(name)]);
  res.setHeader('Accept-Ranges','bytes');
  res.setHeader('Content-Length',data.length);
  res.end(data);
});

function sample(port) {
  const ffmpeg = args => execFileSync('ffmpeg',['-loglevel','error',...args],{cwd:temp});
  ffmpeg(['-f','lavfi','-i','testsrc2=size=640x480:rate=24','-t','14','-g','48',
    '-c:v','libx264','-preset','ultrafast','-movflags','+faststart','test.mp4']);
  ffmpeg(['-i','test.mp4','-c','copy','-hls_time','2','-hls_list_size','0','-hls_playlist_type','vod','test.m3u8']);
  fs.writeFileSync(file('web_sources.json'), JSON.stringify({sources:[
    {key:'demo',name:'测试片源',type:'python',path:'demo.py'},
    {key:'slow',name:'慢速源',type:'python',path:'demo.py',ext:{delay:1.1}}
  ],parsers:[]}));
  fs.writeFileSync(file('demo.py'), `
import time
v = {'vod_id':'1', 'vod_name':'样片', 'vod_pic':''}
class Spider:
    def init(self, extend): self.delay = extend.get('delay',0)
    def homeContent(self, filter):
        channels = [{'type_id':'1','type_name':'电视剧'}]
        channels += [{'type_id':str(i),'type_name':('非常长的频道名称'*12 if i == 2 else '分类')+str(i)} for i in range(2,65)]
        return {'class':channels,'list':[v]}
    def searchContent(self,key,*args):
        time.sleep(self.delay)
        return {'list':[dict(v,vod_name=key,vod_content='简介'*1000)],'pagecount':1}
    def categoryContent(self,tid,pg,*args):
        if tid == '63':
            time.sleep(.35)
            return {'list':[dict(v,vod_name='分类样片'+pg)],'pagecount':2}
        return {'list':[v],'pagecount':1}
    def detailContent(self,ids):
        if ids[0].startswith('fault-'):
            fault = ids[0][6:]
            media = 'http://127.0.0.1:${port}/test.m3u8'
            flags = ['主线路','另一音轨']
            paths = ['HD国语$'+media+'?fault='+fault,'HD粤语$'+media]
            if fault != 'single':
                flags.append('备用线路')
                paths.append('HD国语$'+media)
            return {'list':[{**v,'vod_play_from':'$$$'.join(flags),'vod_play_url':'$$$'.join(paths)}]}
        episodes = ['第%d集$http://127.0.0.1:${port}/test.%s?ep=%d' %
                    (i,'m3u8' if i%2==1 else 'mp4',i) for i in range(1,25)]
        if ids[0] == 'autonext':
            return {'list':[{**v,'vod_play_from':'测试源$$$备用线路','vod_play_url':'$$$'.join(['#'.join(episodes)]*2)}]}
        return {'list':[{**v,'vod_play_from':'测试源','vod_play_url':'#'.join(episodes)}]}
    def playerContent(self,flag,id,vip): return {'url':id.replace('fault=single','fault=always'),'parse':0}
`);
}

async function verifyMissingParts(page, address) {
  await page.goto(address);
  await page.waitForSelector('.card');
  const attempts=[];
  page.on('request',req=>{
    if(req.method()==='POST' && req.url().endsWith('/api/query') && req.postDataJSON().action==='play')
      attempts.push(req.postDataJSON().params.flag);
  });
  async function start(fault){
    attempts.length=0;
    await page.evaluate(async fault=>{
      browserVideo.muted=true;
      await openDetail({_sourceKey:'demo',vod_id:'fault-'+fault,vod_name:'分片测试'});
    },fault);
    await page.click('#episodes button:first-child');
  }
  const playing=flag=>page.waitForFunction(flag=>routeAttempt?.line.flag===flag && playbackRecord?.started &&
    browserVideo.currentTime>.25 && browserVideo.videoWidth>0 && !browserVideo.paused,flag,{timeout:12000});
  await start('once');
  await playing('主线路');
  assert.equal(missingAttempts>1,true);
  assert.deepEqual(attempts,['主线路']);
  assert.doesNotMatch(await page.innerText('#status'),/404|重试/);
  await start('always');
  await playing('备用线路');
  assert.deepEqual(attempts,['主线路','备用线路']);
  await start('later');
  await playing('主线路');
  await playing('备用线路');
  assert.ok(await page.evaluate(()=>routeAttempt.resume>3),'should resume at the end of the healthy buffer');
  await page.selectOption('#line','1');
  assert.ok(await page.locator('#resumeLine').isHidden(),'do not offer to resume on a different language');
  await page.selectOption('#line','0');
  assert.ok(await page.locator('#resumeLine').isVisible());
  await start('once');
  await playing('主线路');
  await page.waitForFunction(()=>browserVideo.currentTime>1);
  await page.selectOption('#line','2');
  await page.click('#resumeLine');
  await playing('备用线路');
  assert.ok(await page.evaluate(()=>routeAttempt.resume>=1 && browserVideo.currentTime>=1));
  await start('single');
  await page.waitForFunction(()=>!routeAttempt && $('status').textContent.includes('404'),null,{timeout:12000});
  assert.deepEqual(attempts,['主线路','主线路']);
  await page.close();
  console.log('VOD fragment retry, language matching, resume and bounded fallback passed');
}

async function verifyAutoNext(page,address) {
  const plays=[],completed=[];
  page.on('request',req=>{
    if(req.method()!=='POST')return;
    if(req.url().endsWith('/api/query') && req.postDataJSON().action==='play'){
      const {flag,id}=req.postDataJSON().params;
      plays.push([flag,Number(new URL(id).searchParams.get('ep'))]);
    }
    if(req.url().endsWith('/api/history')){
      const item=req.postDataJSON();
      if(item.duration && item.position===item.duration)completed.push(item.episode_name);
    }
  });
  page.setDefaultTimeout(12000);
  await page.goto(address);
  await page.waitForSelector('.card');
  await page.evaluate(async()=>{
    browserVideo.muted=true;
    window.naturalEnds=[];
    browserVideo.addEventListener('ended',()=>window.naturalEnds.push(playbackRecord?.episode_name),true);
    await openDetail({_sourceKey:'demo',vod_id:'autonext',vod_name:'连播测试'});
  });
  const playing=n=>page.waitForFunction(n=>playbackRecord?.episode_name==='第'+n+'集' &&
    playbackRecord.started && !video.paused && video.currentTime>.15,n);
  const nearEnd=()=>page.evaluate(()=>{video.currentTime=video.duration-.7;});
  await page.click('#episodes button:nth-child(20)');
  await playing(20);
  await page.evaluate(()=>video.pause());
  await page.selectOption('#line','1');
  assert.deepEqual(plays,[['测试源',20]]);
  await page.evaluate(()=>video.play());
  await nearEnd();
  await playing(21);
  assert.equal(await page.inputValue('#line'),'0');
  assert.equal(await page.innerText('#episodes .active'),'第21集');
  assert.equal(await page.innerText('#episodePages .active'),'21-24集');
  assert.ok(completed.includes('第20集'));
  await page.evaluate(()=>{skipPrefs={enabled:false,intro:0,outro:5};});
  await nearEnd();
  await playing(22);
  await page.evaluate(()=>{skipPrefs={enabled:true,intro:0,outro:5};video.currentTime=video.duration-4;});
  await playing(23);
  await nearEnd();
  await playing(24);
  await nearEnd();
  await page.waitForFunction(()=>browserVideo.ended && playbackRecord?.completed);
  assert.deepEqual(plays,[20,21,22,23,24].map(n=>['测试源',n]));
  assert.deepEqual(await page.evaluate(()=>window.naturalEnds),['第20集','第21集','第23集','第24集']);
  assert.deepEqual(await page.evaluate(()=>{
    const next=(names,i)=>{
      const episodes=names.map(name=>({name}));
      return nextEpisode({flag:'A',episodes},episodes[i])?.name ?? null;
    };
    return [next(['第三集','第二集','第一集'],2),next(['第三集','第二集','第一集'],0),
      next(['第1集','预告','第2集'],0),next(['HD国语','HD粤语'],0),next(['上篇','下篇'],0),
      next(['第1集','第2集','大结局'],1)];
  }),['第二集',null,'第2集',null,'下篇','大结局']);
  await page.evaluate(()=>stop());
  await page.close();
  console.log('Auto-next across pages, MP4/HLS, skip preferences, last episode and line selection passed');
}

async function verify(page, address) {
  const errors=[];
  let historyReads=0;
  page.on('request',req=>{
    if(req.method()==='GET' && new URL(req.url()).pathname==='/api/history')historyReads++;
  });
  page.on('pageerror',e=>errors.push(e.message));
  page.setDefaultTimeout(12000);
  const click = selector => page.click(selector);
  const wait = selector => page.waitForSelector(selector);
  await page.goto(address);
  await wait('.card');
  await page.keyboard.press('Control+k');
  assert.equal(await page.evaluate(()=>document.activeElement.id),'keyword');
  await page.keyboard.press('Escape');
  assert.equal(await page.locator('#continue,#recent').count(),0);
  assert.equal(historyReads,0);
  for (const width of [1280,768,390]) {
    await page.setViewportSize({width,height:800});
    const layout=await page.locator('#categories').evaluate(rail=>{
      const tabs=[...rail.children], tabRects=tabs.map(tab=>tab.getBoundingClientRect());
      return {
        count:tabs.length,
        scrolling:rail.scrollWidth>rail.clientWidth,
        overlaps:tabRects.some((rect,i)=>i>0 && tabRects[i-1].right>rect.left),
        clipped:tabs[2].scrollWidth>tabs[2].clientWidth,
        pageOverflow:document.documentElement.scrollWidth>innerWidth
      };
    });
    assert.deepEqual(layout,{count:65,scrolling:true,overlaps:false,clipped:true,pageOverflow:false},`category layout at ${width}px`);
  }
  await click('#categoryTrigger');
  assert.equal(await page.locator('#categoryChoices button').count(),65);
  assert.ok(await page.locator('#categoryChoices').evaluate(list=>list.scrollHeight>list.clientHeight));
  await page.fill('#categorySearch','分类64');
  await click('#categoryChoices button');
  assert.equal(await page.locator('#categories button.active').textContent(),'分类64');
  assert.equal(await page.locator('#categoryTrigger').getAttribute('aria-expanded'),'false');
  assert.ok(await page.locator('#categories').evaluate(rail=>{
    const selected=rail.querySelector('.active').getBoundingClientRect(), bounds=rail.getBoundingClientRect();
    return rail.scrollLeft>0 && selected.left>=bounds.left-1 && selected.right<=bounds.right+1;
  }));
  await page.setViewportSize({width:1280,height:800});
  const pages=[];
  page.on('request',req=>{
    if(req.method()==='POST' && req.url().endsWith('/api/query') && req.postDataJSON().params?.tid==='63')
      pages.push(req.postDataJSON().params.pg);
  });
  await click('#categories button:nth-child(64)');
  await wait('#list .loading-card');
  await page.getByText('分类样片1',{exact:true}).waitFor();
  await click('#next');
  await page.getByText('分类样片2',{exact:true}).waitFor();
  await click('#prev');
  await page.getByText('分类样片1',{exact:true}).waitFor();
  assert.deepEqual(pages,[1,2]);
  await click('#refreshList');
  await page.getByText('分类样片1',{exact:true}).waitFor();
  assert.equal(pages[2],1);
  await click('#categories button:nth-child(2)');
  await wait('.card');
  await page.fill('#keyword','样片');
  await page.press('#keyword','Enter');
  await wait('#searchSources');
  const firstCard = await wait('#list .card');
  assert.equal(await page.locator('#searchSources .pending').count(),1);
  await wait('#list .card:nth-child(2)');
  assert.ok(await firstCard.evaluate(node=>node.isConnected && node===node.parentNode.firstElementChild));
  await click('#searchSources button:nth-child(3)');
  assert.equal(await page.locator('#list .card').count(),1);
  assert.match(await page.locator('#list .card').innerText(),/慢速源/);
  await click('#searchSources button:nth-child(2)');
  assert.equal(await page.locator('#list .card').count(),1);
  await page.fill('#keyword','新样片');
  await page.press('#keyword','Enter');
  await page.locator('#list .card strong').filter({hasText:'新样片'}).first().waitFor();
  await click('.card');
  await wait('#episodePages button');
  assert.equal(await page.locator('#searchSources .pending').count(),1);
  await click('#episodePages button:last-child');
  assert.equal(await page.locator('#episodes button').count(),4);
  await click('#episodePages button:first-child');
  await click('#favoriteToggle');
  await wait('#favoriteToggle[aria-pressed="true"]');

  for (const [i, ext] of ['HLS','MP4'].entries()) {
    const timing = await page.evaluate(index=>new Promise(resolve=>{
      const video=document.getElementById('video');
      const viewport=document.getElementById('videoViewport');
      let singleLoadingIndicator=false;
      const observer=new MutationObserver(()=>{
        if(viewport.dataset.loading==='startup'){
          singleLoadingIndicator=!document.getElementById('buffering').hidden &&
            document.getElementById('startEpisode').hidden && !video.controls;
        }
      });
      observer.observe(viewport,{attributes:true,attributeFilter:['data-loading']});
      const start=performance.now();
      const fail=setTimeout(()=>{observer.disconnect();resolve(null);},10000);
      video.addEventListener('loadedmetadata',()=>video.requestVideoFrameCallback((now,frame)=>{
        observer.disconnect();
        clearTimeout(fail);
        resolve({width:frame.width,height:frame.height,ms:Math.round(performance.now()-start),singleLoadingIndicator});
      }),{once:true});
      document.querySelectorAll('#episodes button')[index].click();
    }),i);
    assert.equal(timing?.width,640);
    assert.equal(timing?.height,480);
    assert.ok(timing.singleLoadingIndicator,'startup showed an overlapping play button');
    console.log(ext, 'click to frame (ms)',timing.ms);
    if (!i) {
      const fit=()=>page.locator('video').evaluate(v=>[getComputedStyle(v).objectFit,v.clientWidth,v.parentNode.clientWidth]);
      const size=await fit();
      assert.equal(size[0],'contain');
      assert.equal(size[1],size[2]);
      await page.selectOption('#pictureFit','cover');
      assert.equal((await fit())[0],'cover');
      await page.selectOption('#pictureFit','contain');
      await page.selectOption('#playbackSpeed','1.5');
      assert.equal(await page.locator('video').evaluate(v=>v.playbackRate),1.5);
      await click('#browserFullscreen');
      await page.waitForFunction(()=>!!document.fullscreenElement);
      await page.hover('#videoViewport');
      await page.selectOption('#fullscreenSpeed','2');
      assert.equal(await page.locator('video').evaluate(v=>v.playbackRate),2);
      assert.equal((await fit())[0],'contain');
      await click('#browserFullscreen');
      await page.waitForFunction(()=>!document.fullscreenElement);
    } else {
      assert.equal(await page.locator('video').evaluate(v=>v.playbackRate),2);
      await page.selectOption('#playbackSpeed','1.25');
    }
    await page.waitForFunction(()=>document.querySelector('#downloadVideo span').textContent==='下载本集');
    await click('#downloadVideo');
  }
  await click('#backBrowse');
  await click('#downloadsOpen');
  await page.waitForFunction(()=>{
    const rows=[...document.querySelectorAll('#downloadList article')];
    return rows.length===2 && rows.every(row=>row.textContent.includes('已保存'));
  });
  await click('#closeDownloads');
  assert.equal(historyReads,0);
  await click('#historyOpen');
  await wait('#historyList .history-row');
  await click('#clearHistory');
  await click('#cancelClear');
  await wait('#historyList .history-row');
  await click('#clearHistory');
  await click('#confirmClear');
  await wait('#historyList .history-empty');
  await click('#closeHistory');
  await page.reload();
  await wait('.card');
  assert.equal(await page.inputValue('#playbackSpeed'),'1.25');
  await click('#historyOpen');
  await wait('#historyList .history-empty');
  assert.equal(await page.locator('#historyTotal').textContent(),'0 条记录');
  await click('#closeHistory');
  await click('#favoritesOpen');
  await click('#favoritesList .primary-button');
  await click('#favoriteToggle');
  await wait('#favoriteToggle[aria-pressed="false"]');
  await click('#episodes button:nth-child(3)');
  await click('#downloadVideo');
  await click('#playerDownloads');
  const action='#downloadList article:first-child button:first-child';
  await page.locator('#downloadList article:first-child').getByRole('button',{name:'暂停'}).click();
  await page.waitForFunction(selector=>document.querySelector(selector).textContent==='继续下载',action);
  await click(action);
  await page.locator('#downloadList article:first-child').getByRole('button',{name:'取消下载'}).click();
  await click('#confirmDiscardDownload');
  await page.waitForFunction(()=>document.querySelector('#downloadList article').textContent.includes('已取消'));
  blockDownloadSegment=true;
  await click(action);
  await page.waitForFunction(selector=>document.querySelector(selector).textContent==='继续下载',action);
  assert.match(await page.locator('#downloadList article:first-child small').textContent(),/HTTP 502.*已保留/);
  assert.ok(await page.locator('#downloadList article:first-child progress').evaluate(progress=>progress.value>0 && !progress.hidden));
  const failedRow=page.locator('#downloadList article').filter({hasText:'样片 第3集'});
  await failedRow.getByRole('button',{name:'放弃'}).click();
  await click('#keepDownload');
  await failedRow.getByRole('button',{name:'继续下载'}).waitFor();
  await failedRow.getByRole('button',{name:'放弃'}).click();
  await click('#confirmDiscardDownload');
  await failedRow.waitFor({state:'detached'});
  assert.equal(await page.locator('#downloadList article').count(),2);
  await click('#closeDownloads');
  blockDownloadSegment=false;
  await click('#downloadVideo');
  await click('#playerDownloads');
  await failedRow.getByRole('button',{name:'打开目录'}).waitFor();
  await click('#closeDownloads');
  const saved=name=>fs.readFileSync(file(path.join('Downloads','好看视频',name)));
  const ts=Buffer.concat(fs.readFileSync(file('test.m3u8'),'utf8').split('\n')
    .filter(s=>s.endsWith('.ts')).map(s=>fs.readFileSync(file(s))));
  assert.ok(saved('样片 第1集.ts').equals(ts));
  assert.ok(saved('样片 第2集.mp4').equals(fs.readFileSync(file('test.mp4'))));
  assert.ok(saved('样片 第3集.ts').equals(ts));
  await click('#playerDownloads');
  await failedRow.waitFor();
  fs.unlinkSync(file(path.join('Downloads','好看视频','样片 第3集.ts')));
  await failedRow.waitFor({state:'detached'});
  assert.equal(await page.locator('#downloadList article').count(),2);
  const completedRow=page.locator('#downloadList article').filter({hasText:'样片 第2集'});
  await completedRow.getByRole('button',{name:'删除记录'}).click();
  assert.match(await page.locator('#discardDownloadText').innerText(),/视频会保留/);
  await click('#keepDownload');
  await completedRow.getByRole('button',{name:'删除记录'}).click();
  await page.getByRole('button',{name:'确认删除'}).click();
  await completedRow.waitFor({state:'detached'});
  assert.ok(saved('样片 第2集.mp4').equals(fs.readFileSync(file('test.mp4'))));
  await page.evaluate(()=>refreshDownloads());
  assert.equal(await page.locator('#downloadList article').count(),1);
  await click('#closeDownloads');
  await click('#playbackSettings');
  await click('#closePlaybackSettings');
  await click('#backBrowse');
  await click('#home');
  await click('#settings');
  for(const pane of ['subscribe','import','parsers','sources'])await click('[data-pane="'+pane+'"]');
  await click('#closeSettings');
  for(const width of [390,768,1024,1440]){
    await page.setViewportSize({width,height:800});
    assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),width);
  }
  assert.deepEqual(errors,[]);
}

async function verifyUpdates(page,address) {
  page.setDefaultTimeout(6000);
  let checks=0, installs=0;
  await page.addInitScript(()=>Object.defineProperty(navigator,'clipboard',{
    value:{writeText:async value=>{window.copiedURL=value;}}
  }));
  const state={current:'1.0.9',latest:'',phase:'idle',configured:true,progress:null};
  await page.route('**/api/config',async route=>{
    const original=await route.fetch();
    return route.fulfill({response:original,json:{...await original.json(),desktop:true}});
  });
  await page.route('**/api/native/updates/*',async route=>{
    const request=route.request();
    assert.ok(request.headers()['x-tvbox-token']);
    if(request.url().endsWith('/check')){
      checks++;
      if(checks===2)return route.fulfill({status:503,json:{error:'暂时无法连接'}});
      state.phase='checking';
    }else if(request.url().endsWith('/install')){
      installs++;
      state.phase='downloading';state.progress=35;
    }else if(state.phase==='checking'){
      Object.assign(state,{phase:'available',latest:'1.0.13',notes:'更新说明'});
    }else if(state.phase==='downloading'){
      Object.assign(state,installs===1?
        {phase:'available',message:'安装包下载服务器连接超时',manual_url:'https://example.org/installer.exe'}:
        {phase:'available',message:'安装包校验失败',manual_url:''});
    }
    return route.fulfill({json:state});
  });
  await page.goto(address+'?shell=desktop');
  await page.waitForSelector('#updateBanner');
  assert.equal(await page.locator('#quitApp').evaluate(button=>button.hidden),process.platform==='darwin',
    'macOS uses the Dock quit command instead of the in-page quit button');
  assert.equal(await page.textContent('#updateSummary'),'发现新版本 1.0.13');
  assert.equal(checks,1);
  assert.equal(installs,0);
  await page.click('#viewUpdate');
  await page.waitForSelector('#installUpdate');
  assert.equal(await page.textContent('#updateNotes'),'更新说明');
  await page.click('#checkUpdate');
  await page.getByText('暂时无法连接',{exact:true}).waitFor();
  await page.click('#checkUpdate');
  await page.waitForSelector('#installUpdate');
  assert.equal(checks,3);
  await page.click('#installUpdate');
  await page.waitForSelector('#updateProgress');
  await page.click('#copyUpdateURL');
  assert.equal(await page.evaluate(()=>window.copiedURL),'https://example.org/installer.exe');
  await page.click('#installUpdate');
  await page.getByText('安装包校验失败',{exact:true}).waitFor();
  assert.ok(await page.isHidden('#copyUpdateURL'));
  assert.equal(installs,2);
  assert.ok(await page.isEnabled('#installUpdate'));
  await page.click('#closeAdvanced');
  await page.click('#dismissUpdate');
  assert.ok(await page.isHidden('#updateBanner'));
  assert.ok(await page.isVisible('#updateBadge'));
  await page.close();
  console.log('Desktop update notification, retry and download controls passed');
}

// Exercise the macOS desktop HLS selection in Chrome. Require a decoded frame
// both before and after seeking, since audio alone also emits "playing".
async function verifyHEVC(page, address) {
  page.setDefaultTimeout(12000);
  let vlcAttempts=0;
  await page.route('**/api/native/available',route=>route.fulfill({json:{available:true}}));
  await page.route('**/api/native/stop',route=>route.fulfill({json:{ok:true}}));
  await page.route('**/api/native/load',route=>{
    vlcAttempts++;
    return route.fulfill({status:502,json:{error:'VLC fallback test'}});
  });
  await page.goto(address+'?shell=desktop');
  await page.waitForSelector('.card');
  if (!await page.evaluate(()=>browserSupportsHevc()) ||
      !execFileSync('ffmpeg',['-hide_banner','-encoders'],{encoding:'utf8'}).includes('libx265')) {
    console.log('Skipping HEVC sample (requires HEVC MSE and libx265)');
    return;
  }
  execFileSync('ffmpeg',['-loglevel','error','-i','test.mp4','-f','lavfi','-i','sine=frequency=400',
    '-t','12','-c:v','libx265','-preset','ultrafast','-x265-params','log-level=error:keyint=48',
    '-c:a','aac','-hls_time','2','-hls_list_size','0','-hls_playlist_type','vod','hevc.m3u8'],{cwd:temp});
  let releaseSeek;
  seekGate=new Promise(resolve=>{releaseSeek=resolve;});
  try {
    const size=await page.evaluate(async port=>{
      const v=document.querySelector('video');
      v.muted=true;
      const first=new Promise((resolve,reject)=>{
        const timer=setTimeout(()=>reject(Error('HEVC first frame timeout')),10000);
        v.requestVideoFrameCallback((_,frame)=>{clearTimeout(timer);resolve([frame.width,frame.height]);});
      });
      await playDirect('http://127.0.0.1:'+port+'/hevc.m3u8');
      return first;
    },media.address().port);
    assert.deepEqual(size,[640,480]);
    assert.equal(vlcAttempts,1,'macOS should try VLC before the browser');
    assert.equal(await page.evaluate(()=>desktopPlayback?.engine),'browser');
    await page.waitForFunction(()=>seekPreview.saved && !video.paused);
    await page.evaluate(()=>{video.currentTime=8;video.currentTime=9;});
    await page.waitForFunction(()=>$('bufferingText').textContent==='跳转加载中…' && !$('buffering').hidden && !$('seekFrame').hidden && video.paused);
    assert.ok(await page.locator('#seekFrame').evaluate(canvas=>{
      const pixels=canvas.getContext('2d').getImageData(0,0,canvas.width,canvas.height).data;
      return pixels.some((value,index)=>index%4!==3 && value>32);
    }), 'seek preview was black');
  } finally {
    seekGate=null;
    releaseSeek();
  }
  const resumed=await page.evaluate(()=>new Promise((resolve,reject)=>{
    const timer=setTimeout(()=>reject(Error('HEVC frame timeout')),10000);
    function check(_,frame){
      if(frame.mediaTime<8.8){video.requestVideoFrameCallback(check);return;}
      clearTimeout(timer);
      resolve([frame.width,frame.height,hlsEngine,hls?.config.progressive]);
    }
    video.requestVideoFrameCallback(check);
  }));
  assert.deepEqual(resumed,[640,480,'mse',true]);
  await page.waitForFunction(()=>$('seekFrame').hidden && $('buffering').hidden && !video.controls && !$('nativeControls').hidden);
  await page.click('[data-native="pause"]');
  await page.waitForFunction(()=>video.paused && desktopControls.pause.getAttribute('aria-label')==='播放');
  await page.evaluate(()=>{
    const seek=desktopControls.seek;
    seek.value='1';
    seek.dispatchEvent(new Event('input'));
    seek.dispatchEvent(new Event('change'));
  });
  await page.waitForFunction(()=>video.paused && !video.seeking && $('seekFrame').hidden && Math.abs(video.currentTime-1)<.1);
  await page.click('[data-native="pause"]');
  await page.waitForFunction(()=>!video.paused && desktopControls.pause.getAttribute('aria-label')==='暂停');
  console.log('macOS VLC priority and HEVC browser fallback passed');
}

async function verifyPiP(page,address) {
  await page.goto(address);
  await page.waitForSelector('.card');
  await page.evaluate(async()=>{
    browserVideo.muted=true;
    await openDetail({_sourceKey:'demo',vod_id:'1',vod_name:'画中画测试'});
  });
  assert.ok(await page.isHidden('#browserPiP'));
  await page.click('#episodes button:nth-child(2)');
  await page.waitForFunction(()=>playbackRecord?.started && video.videoWidth>0);
  const result=await page.evaluate(async()=>{
    const epoch=playingEpoch;
    let current=null,hidden=false,seekTo,clock;
    Object.defineProperty(navigator,'mediaSession',{value:{
      setActionHandler:(action,handler)=>{if(action==='seekto')seekTo=handler;},
      setPositionState:value=>{clock=value;}
    }});
    // Headless browsers do not provide a system PiP window. Exercise the
    // standard media-element events including a close from outside the page.
    Object.defineProperties(document,{
      pictureInPictureEnabled:{value:true},
      pictureInPictureElement:{get:()=>current},
      hidden:{get:()=>hidden}
    });
    browserVideo.requestPictureInPicture=async()=>{
      current=browserVideo;browserVideo.dispatchEvent(new Event('enterpictureinpicture'));
    };
    document.exitPictureInPicture=async()=>{
      current=null;browserVideo.dispatchEvent(new Event('leavepictureinpicture'));
    };
    renderPiP();
    const button=$('browserPiP');
    button.click();
    hidden=true;document.dispatchEvent(new Event('visibilitychange'));
    const open=[button.hidden,button.getAttribute('aria-pressed'),$('pipPlaceholder').hidden,video.paused];
    const hasClock=clock?.duration===browserVideo.duration && clock?.position>=0;
    seekTo({seekTime:2});
    const sought=Math.abs(browserVideo.currentTime-2)<.1;
    await document.exitPictureInPicture();
    const cleared=seekTo===null && clock===undefined;
    const closed=[button.getAttribute('aria-pressed'),$('pipPlaceholder').hidden,video.paused];
    hidden=false;document.dispatchEvent(new Event('visibilitychange'));
    button.click();$('pipReturn').click();
    const returned=epoch===playingEpoch && !inPiP();
    await stop();
    return {open,closed,returned,hidden:button.hidden,hasClock,sought,cleared};
  });
  assert.deepEqual(result,{open:[false,'true',false,false],closed:['false',true,true],returned:true,hidden:true,hasClock:true,sought:true,cleared:true});
  await page.close();
  console.log('Browser PiP visibility, external close and return passed');
}

async function verifyNativeSeek(page,address) {
  await page.goto(address);
  const result=await page.evaluate(async()=>{
    let receive,layout;
    const bridge={
      subscribe:callback=>{receive=callback;},
      bounds:async value=>{layout=value;},load:async()=>{},stop:async()=>{},control:async()=>{}
    };
    nativeController=new NativeVideoController({bridge,element:browserVideo,controls:desktopControls,
      viewport:$('videoViewport'),status,fullscreen:async()=>{}});
    $('playerSection').hidden=false;
    video=nativeController.media;
    await nativeController.load('/media/native-fixture',0,playingEpoch);
    const report=(position,buffering,paused=false)=>receive({type:'state',session:playingEpoch,position,duration:120,
      seeking:false,paused,buffering,width:640,height:480,frameReady:true});
    const state=()=>[video.seeking,Number($('nativeControls').querySelector('[data-native=seek]').value),
      $('videoViewport').dataset.loading || '',$('buffering').hidden];
    playbackRecord={kind:'source',started:true};
    report(10,false);
    $('nativePiP').click();
    let hidden=true;
    Object.defineProperty(document,'hidden',{get:()=>hidden});
    nativeController.syncBounds();
    const detached=[layout.pip,layout.visible,$('pipPlaceholder').hidden];
    const seeks=[];
    bridge.control=async(action,value,session,seq)=>{if(action==='seek')seeks.push([value,session===playingEpoch,seq]);};
    const pipSeek=(position,session=playingEpoch)=>receive({type:'pipseek',session,position});
    pipSeek(40,playingEpoch-1);
    pipSeek(NaN);
    report(10,false,true);
    window.dispatchEvent(new CustomEvent('seekvlcpip',{detail:{session:playingEpoch,position:30}}));
    const preview=[video.paused,video.seeking,state()[1]];
    report(30,false,true);
    const after=[video.paused,video.seeking,state()[1]];
    pipSeek(200);
    report(120,false,true);
    receive({type:'state',session:playingEpoch,duration:0});
    pipSeek(20);
    report(10,false);
    receive({type:'leavepip',session:playingEpoch-1});
    const staleIgnored=layout.pip;
    receive({type:'leavepip',session:playingEpoch});
    pipSeek(50);
    const returned=[layout.pip,layout.visible,$('pipPlaceholder').hidden];
    hidden=false;nativeController.syncBounds();
    playbackRecord=null;
    await nativeController.control('seek',70);
    report(10,false);
    const oldPosition=state();
    report(70,true);
    await new Promise(resolve=>setTimeout(resolve,300));
    const waiting=state();
    report(70,false);
    const arrived=state();
    const button=desktopControls.pause;
    const icon=()=>[button.textContent,button.getAttribute('aria-label'),video.paused];
    button.click();
    const paused=icon();
    report(70,false);
    const latePlaying=icon();
    report(70,false,true);
    button.click();
    const resumed=icon();
    report(70,false,true);
    const latePaused=icon();
    report(70,false);
    bridge.control=async()=>{throw Error('control failed');};
    await nativeController.control('pause',true);
    return {detached,staleIgnored,returned,seeks,preview,after,seek:[oldPosition,waiting,arrived],icons:[paused,latePlaying,resumed,latePaused,icon()]};
  });
  assert.deepEqual(result.detached,[true,true,false]);
  assert.equal(result.staleIgnored,true);
  assert.deepEqual(result.seeks,[[30,true,1],[120,true,2],[70,true,3]]);
  assert.deepEqual(result.preview,[true,true,30]);
  assert.deepEqual(result.after,[true,false,30]);
  assert.deepEqual(result.returned,[false,false,true]);
  assert.deepEqual(result.seek,[[true,70,'',true],[true,70,'seek',true],[false,70,'',true]]);
  const play=['▶','播放',true], pause=['Ⅱ','暂停',false];
  assert.deepEqual(result.icons,[play,play,pause,pause,pause]);
}

function launchApp(executable) {
  const child=spawn(executable,[],{cwd:root,stdio:['pipe','pipe','inherit'],env:{
    ...process.env,TVBOX_DATA_DIR:temp,HOME:temp,USERPROFILE:temp,YINGSHI_RESOURCE_ROOT:root,
    TVBOX_DESKTOP_MANAGED:'1',TVBOX_PORT:'0'
  }});
  const address=new Promise((resolve,reject)=>{
    const timer=setTimeout(()=>reject(new Error('startup timeout')),10000);
    child.stdout.once('data',data=>{clearTimeout(timer);resolve('http://127.0.0.1:'+Number(data.toString().trim()));});
    child.once('exit',()=>{clearTimeout(timer);reject(new Error('app exited'));});
  });
  return {child,address};
}

async function closeApp(child) {
  if(!child || child.exitCode!==null)return;
  const stopped=once(child,'exit');
  child.stdin.end();
  const timer=setTimeout(()=>child.kill(),6000);
  try {
    const [code]=await stopped;
    assert.equal(code,0);
  } finally {
    clearTimeout(timer);
  }
}

async function beginRestartDownload(page,address) {
  await page.goto(address);
  await page.waitForSelector('.card');
  const task=await page.evaluate(async port=>{
    const media=await api('/api/direct',{url:'http://127.0.0.1:'+port+'/test.mp4?restart=1'});
    return api('/api/download',{media:media.url,title:'退出续传'});
  },media.address().port);
  await page.evaluate(async ({id,prefix})=>{
    const end=performance.now()+5000;
    while(performance.now()<end){
      const task=await api('/api/download?id='+id);
      if(task.done===prefix)return;
      await new Promise(resolve=>setTimeout(resolve,50));
    }
    throw Error('Download did not reach its checkpoint');
  },{id:task.id,prefix:restartPrefix});
  return task.id;
}

async function finishRestartDownload(page,address,id) {
  await page.goto(address);
  await page.click('#downloadsOpen');
  const row=page.locator('#downloadList article').filter({hasText:'退出续传'});
  const reply=page.waitForResponse(response=>response.url().endsWith('/api/download/resume'),{timeout:5000});
  await row.getByRole('button',{name:'继续下载'}).click();
  const response=await reply;
  const result=await response.json();
  assert.ok(response.ok(),JSON.stringify(result));
  await row.getByRole('button',{name:'打开目录'}).waitFor({timeout:10000}).catch(async error=>{
    throw Error(`Resume did not finish: ${await row.innerText()} · ${JSON.stringify(restartRequests)} · ${JSON.stringify(result)}`,{cause:error});
  });
  const task=await page.evaluate(id=>api('/api/download?id='+id),id);
  assert.equal(task.state,'done');
  assert.deepEqual(restartRanges,[`bytes=${restartPrefix}-`]);
  assert.ok(fs.readFileSync(task.path).equals(fs.readFileSync(file('test.mp4'))));
  console.log('Download resumed across a real application restart');
}

async function run() {
  let browser, child;
  try {
    media.listen(0,'127.0.0.1');
    await once(media,'listening');
    sample(media.address().port);
    const localGo = path.join(root,'.tools','go','bin','go');
    const executable=file(process.platform==='win32'?'app.exe':'app');
    execFileSync(process.env.GO || (fs.existsSync(localGo)?localGo:'go'),
      ['build','-o',executable,'./cmd/yingshi'],{cwd:root});
    let running=launchApp(executable);
    child=running.child;
    const address=await running.address;
    browser=await chromium.launch({channel:'chrome',headless:true,args:['--autoplay-policy=no-user-gesture-required']});
    await verifyMissingParts(await browser.newPage(),address);
    await verifyAutoNext(await browser.newPage(),address);
    await verifyUpdates(await browser.newPage(),address);
    await verify(await browser.newPage({viewport:{width:1280,height:800}}),address);
    if(process.platform==='darwin')await verifyHEVC(await browser.newPage(),address);
    await verifyPiP(await browser.newPage(),address);
    await verifyNativeSeek(await browser.newPage(),address);
    const page=await browser.newPage();
    const checkpoint=await beginRestartDownload(page,address);
    await closeApp(child);
    const saved=JSON.parse(fs.readFileSync(file(path.join('.runtime','download-jobs',checkpoint+'.json')),'utf8'));
    assert.equal(saved.size,restartPrefix);
    running=launchApp(executable);
    child=running.child;
    await finishRestartDownload(page,await running.address,checkpoint);
    console.log('Playback regression passed');
  } finally {
    await browser?.close();
    await closeApp(child);
    media.close();
    fs.rmSync(temp,{recursive:true,force:true});
  }
}
run().catch(error=>{console.error(error);process.exitCode=1;});
