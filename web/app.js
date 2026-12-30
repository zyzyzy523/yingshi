'use strict';
const $ = id => document.getElementById(id);
let token = '', cfg, source = '', page = 1, sourceDirectory = '';
let mobileViewer=false, sourceOrderBusy=false, configWriteBusy=false, draggedSourceKey='';
let subscription={enabled:false,url:'',last_success:0,error:''};
let view = {action:'home', params:{}}, classes = [], filters = {}, request = 0;
const EPISODES_PER_PAGE=20;
let episodePage=0;
let lines = [], episode = null, original = '', hls = null, dash = null, job = '', playingEpoch = 0;
let jobHeartbeat = null;
function keepJobAlive(id){
  clearTimeout(jobHeartbeat);
  jobHeartbeat=setTimeout(async()=>{
    if(job!==id)return;
    await api('/api/touch',{job:id}).catch(()=>{});
    if(job===id)keepJobAlive(id);
  },30000);
}
let editingKey = null, editorNew = false;
let searchState = null, detailRequest = 0, episodeRequest = 0, codecFallbackEpoch = -1;
// Foreground fetches are aborted when superseded: a stale query would keep
// one of the browser's few connections to the local server busy, so rapid
// source switching used to wait for the previous source to finish.
let listController = null, detailController = null, prefetch = null;
function cancelPrefetch() {
  prefetch?.controller.abort();
  prefetch=null;
}
let hlsEngine = '', msePreference = 0, browserDecodeTried = false;
const browserVideo = $('video');
let video = browserVideo, nativeController = null, nativeAvailable = null;
let desktopPlayback=null, directStartupTimer=null;
function desktopPlaybackEnabled(){return !mobileViewer && Boolean(window.desktopApp?.player);}
const desktopShell=new URLSearchParams(location.search).get('shell')==='desktop';
let appPlatform = '';
function applyPlaybackPolicy(){
  // Desktop playback chooses the engine automatically.
  $('mode').hidden=true;
  const fixed=desktopPlaybackEnabled();$('mode').disabled=fixed;
  if(fixed)$('mode').value='original';
}
applyPlaybackPolicy();
async function prepareNativePlayer(){
  if(mobileViewer || !window.desktopApp?.player || !window.NativeVideoController)return false;
  if(nativeAvailable===null)nativeAvailable=Boolean((await window.desktopApp.player.available()).available);
  if(!nativeAvailable)return false;
  $('mode').options[0].textContent='内置播放器';
  $('mode').options[1].textContent='兼容播放';
  if(!nativeController)nativeController=new window.NativeVideoController({bridge:window.desktopApp.player,element:browserVideo,
    controls:desktopControls,viewport:$('videoViewport'),status,onError:(message,epoch)=>playbackFailed(epoch,message),
    onVODPart:event=>{
      if(desktopPlayback?.watch===event.watch)observeVODPart(playingEpoch,event.status===404,true);
    },
    onFullscreen:syncDesktopFullscreen,
    fullscreen:value=>window.desktopApp.player.fullscreen(value)});
  return true;
}
const videoViewport = $('videoViewport');
const desktopControls = new DesktopPlaybackControls($('nativeControls'),videoViewport);
function showBrowserControls(){
  browserVideo.controls=desktopControls.media!==browserVideo && !nativeController?.active;
}
for(const event of ['loadedmetadata','durationchange','timeupdate','seeking','seeked','play','pause','ended','volumechange']){
  browserVideo.addEventListener(event,()=>{
    if(desktopControls.media!==browserVideo)return;
    desktopControls.render();
    if(event==='play' || event==='pause' || event==='ended')desktopControls.reveal();
  });
}
const seekPreview = new VideoSeekPreview(browserVideo,$('seekFrame'),active=>{
  if(!active && browserVideo.readyState>=2)showBrowserControls();
  setBuffering(active,'seek');
},()=>tryVideoPlay(playingEpoch));
const audioSettings = new AudioSettings(browserVideo, () => ({
  epoch:playingEpoch, playing:Boolean(playbackRecord && playbackRecord.kind!=='embed'),
  native:nativeController?.active ? nativeController : null, hls, dash, systemHls:hlsEngine==='native'
}));
let bufferMultiplier=1;
function dashBufferSettings(multiplier){
  return {streaming:{buffer:{bufferTimeDefault:18*multiplier,bufferTimeAtTopQuality:30*multiplier,
    bufferTimeAtTopQualityLongForm:60*multiplier}}};
}
function hlsBufferSettings(multiplier){
  return {maxBufferLength:30*multiplier,maxMaxBufferLength:60*multiplier};
}
$('bufferMultiplier').onchange=async event=>{
  const input=event.target;
  input.disabled=true;
  try{
    const saved=await api('/api/buffer/settings',{multiplier:Number(input.value)});
    bufferMultiplier=saved.multiplier;
    $('bufferNotice').textContent='已保存，下次加载视频时生效。';
    if(hls || dash){
      if(hls)Object.assign(hls.config,hlsBufferSettings(bufferMultiplier));
      if(dash)dash.updateSettings(dashBufferSettings(bufferMultiplier));
      $('bufferNotice').textContent='已保存，当前视频已使用新的缓冲设置。';
    }
  }catch(error){
    input.value=String(bufferMultiplier);
    $('bufferNotice').textContent=error.message;
  }finally{input.disabled=false;}
};
// Browser PiP stays with the media element. VLC moves its decoder surface
// into a floating native window, retaining the current audio track and clock.
function browserPiPActive(){
  return document.pictureInPictureElement===browserVideo || browserVideo.webkitPresentationMode==='picture-in-picture';
}
function inPiP(){
  return nativeController?.active?nativeController.pip:browserPiPActive();
}
// The browser owns its PiP chrome. Publish the clock and accept seeks on
// systems that expose a scrubber through Media Session.
let pipClockActive=false;
function syncBrowserPiPClock(){
  const session=navigator.mediaSession;
  if(!session)return;
  const {duration,currentTime,playbackRate}=browserVideo;
  const active=browserPiPActive() && !nativeController?.active && Number.isFinite(duration) && duration>0;
  if(active!==pipClockActive){
    pipClockActive=active;
    try{
      session.setActionHandler('seekto',active?({seekTime})=>{
        if(pipClockActive && Number.isFinite(seekTime))browserVideo.currentTime=Math.max(0,Math.min(browserVideo.duration,seekTime));
      }:null);
    }catch{}
    if(!active){try{session.setPositionState?.();}catch{}}
  }
  if(active){
    try{session.setPositionState?.({duration,position:Math.min(duration,Math.max(0,currentTime)),playbackRate});}catch{}
  }
}
for(const name of ['timeupdate','ratechange','durationchange','seeked']){
  browserVideo.addEventListener(name,()=>{if(pipClockActive || browserPiPActive())syncBrowserPiPClock();});
}
function renderPiP(){
  syncBrowserPiPClock();
  const native=nativeController?.active,active=inPiP();
  const supported=native || (document.pictureInPictureEnabled && browserVideo.requestPictureInPicture) ||
    browserVideo.webkitSupportsPresentationMode?.('picture-in-picture');
  const ready=active || (supported && video.videoWidth>0 && $('parserFrame').hidden && playbackRecord);
  const shared=Boolean(desktopControls.media);
  const label=active?'退出画中画':'画中画';
  for(const button of [$('nativePiP'),$('browserPiP')]){
    button.hidden=!ready || (button===$('nativePiP'))!==shared;
    button.title=label;
    button.setAttribute('aria-label',label);
    button.setAttribute('aria-pressed',String(active));
  }
  $('browserPiP').querySelector('span').textContent=label;
  $('pipPlaceholder').hidden=!active;
}
async function exitBrowserPiP(){
  if(document.pictureInPictureElement===browserVideo)await document.exitPictureInPicture();
  else if(browserVideo.webkitPresentationMode==='picture-in-picture')browserVideo.webkitSetPresentationMode('inline');
}
async function togglePiP(){
  const epoch=playingEpoch;
  try{
    if(nativeController?.active){
      if(nativeController.fullscreenActive)await nativeController.fullscreen(false);
      if(epoch===playingEpoch && nativeController.active)nativeController.setPiP(!nativeController.pip);
    }else if(browserPiPActive()){
      await exitBrowserPiP();
    }else if(browserVideo.videoWidth){
      if(document.pictureInPictureEnabled && browserVideo.requestPictureInPicture)await browserVideo.requestPictureInPicture();
      else browserVideo.webkitSetPresentationMode('picture-in-picture');
      if(epoch!==playingEpoch)await exitBrowserPiP();
      else if(browserFullscreenActive())await toggleBrowserFullscreen(false);
    }
  }catch{
    if(epoch===playingEpoch)status('画中画切换失败，请检查系统或浏览器是否允许画中画。');
  }finally{renderPiP();}
}
$('nativePiP').onclick=$('browserPiP').onclick=$('pipReturn').onclick=togglePiP;
for(const name of ['playing','loadeddata','resize','emptied','pipchange','enterpictureinpicture','leavepictureinpicture','webkitpresentationmodechanged']){
  browserVideo.addEventListener(name,renderPiP);
}
window.addEventListener('leavevlcpip',()=>{if(nativeController?.pip)nativeController.setPiP(false);});
window.addEventListener('togglevlcpip',()=>{if(nativeController?.pip)desktopControls.pause.click();});
window.addEventListener('seekvlcpip',({detail})=>nativeController?.receive({type:'pipseek',session:detail?.session,position:detail?.position}));
window.addEventListener('keydown',event=>{
  if(event.key==='Escape' && nativeController?.pip && !document.querySelector('dialog[open]')){
    event.preventDefault();nativeController.setPiP(false);
  }
});
const fullscreenButton = $('browserFullscreen');
const speedControls=document.querySelectorAll('select[data-speed]');
const speeds=[0.5,0.75,1,1.25,1.5,1.75,2,2.5,3];
let playbackSpeed=1;
try{
  const saved=Number(localStorage.getItem('playback-speed'));
  if(speeds.includes(saved))playbackSpeed=saved;
}catch{}
function applySpeed(){
  if(nativeController?.active){
    if(nativeController.started)nativeController.control('speed',playbackSpeed);
  }else{
    browserVideo.defaultPlaybackRate=playbackSpeed;
    if(browserVideo.playbackRate!==playbackSpeed)browserVideo.playbackRate=playbackSpeed;
  }
}
for(const control of speedControls){
  for(const speed of speeds)control.add(new Option(speed===1?'倍速 1×':speed+'×',String(speed)));
  control.value=String(playbackSpeed);
  control.onchange=()=>{
    playbackSpeed=Number(control.value);
    for(const other of speedControls)other.value=control.value;
    try{localStorage.setItem('playback-speed',control.value);}catch{}
    applySpeed();
  };
}
applySpeed();
const fitSelector=$('pictureFit');
videoViewport.dataset.fit=fitSelector.value;
fitSelector.onchange=()=>{
  videoViewport.dataset.fit=fitSelector.value;
  nativeController?.syncBounds();
};
let desktopFullscreen = false, fullscreenPending = null;
if(window.desktopApp?.setFullscreen)browserVideo.controlsList?.add('nofullscreen');
function browserFullscreenActive(){
  return desktopFullscreen || document.fullscreenElement===videoViewport ||
    document.fullscreenElement===browserVideo || browserVideo.webkitDisplayingFullscreen===true;
}
function syncBrowserFullscreen(){
  fullscreenButton.textContent=browserFullscreenActive()?'⛶ 退出全屏':'⛶ 全屏';
}
function syncDesktopFullscreen(active){
  desktopFullscreen=Boolean(active);
  const shared=Boolean(desktopControls.media);
  document.body.classList.toggle('native-fullscreen',shared && desktopFullscreen);
  videoViewport.classList.toggle('desktop-video-fullscreen',!shared && desktopFullscreen);
  document.body.classList.toggle('desktop-video-fullscreen-active',!shared && desktopFullscreen);
  if(shared)desktopControls.setFullscreen(desktopFullscreen);
}
async function changeBrowserFullscreen(active){
  if(active && browserPiPActive())await exitBrowserPiP();
  if(window.desktopApp?.setFullscreen){
    const state=await window.desktopApp.setFullscreen(active);
    syncDesktopFullscreen(state.fullscreen);
  }else if(active){
    if(document.fullscreenEnabled && videoViewport.requestFullscreen)await videoViewport.requestFullscreen();
    else if(browserVideo.webkitEnterFullscreen)browserVideo.webkitEnterFullscreen();
    else throw Error('当前浏览器不支持全屏');
  }else if(document.fullscreenElement===videoViewport || document.fullscreenElement===browserVideo){
    await document.exitFullscreen();
  }else if(browserVideo.webkitDisplayingFullscreen){
    browserVideo.webkitExitFullscreen();
  }
}
function toggleBrowserFullscreen(active){
  if(fullscreenPending)return active===false?fullscreenPending.then(()=>toggleBrowserFullscreen(false)):fullscreenPending;
  if(nativeController?.active || (active===false && !browserFullscreenActive()))return Promise.resolve();
  fullscreenPending=changeBrowserFullscreen(active ?? !browserFullscreenActive())
    .catch(error=>status('全屏切换失败：'+error.message))
    .finally(()=>{fullscreenPending=null;syncBrowserFullscreen();});
  return fullscreenPending;
}
fullscreenButton.onclick=()=>toggleBrowserFullscreen();
window.addEventListener('fullscreenchange',syncBrowserFullscreen);
browserVideo.addEventListener('webkitbeginfullscreen',syncBrowserFullscreen);
browserVideo.addEventListener('webkitendfullscreen',syncBrowserFullscreen);
browserVideo.addEventListener('dblclick',event=>{
  if(nativeController?.active || (!browserVideo.currentSrc && !browserVideo.src))return;
  event.preventDefault();
  toggleBrowserFullscreen();
});
window.addEventListener('keydown',event=>{
  if(!nativeController?.active && desktopShell && !$('playerSection').hidden && $('parserFrame').hidden &&
    !document.querySelector('dialog[open]') && !event.metaKey && !event.ctrlKey && !event.altKey &&
    !/INPUT|SELECT|TEXTAREA/.test(event.target.tagName) && browserVideo.currentSrc){
    if(event.key.toLowerCase()==='f'){event.preventDefault();toggleBrowserFullscreen();return;}
    if(event.key==='ArrowLeft' || event.key==='ArrowRight'){
      event.preventDefault();
      browserVideo.currentTime=Math.max(0,browserVideo.currentTime+(event.key==='ArrowLeft'?-10:10));return;
    }
    if(event.code==='Space' && event.target.tagName!=='BUTTON'){
      event.preventDefault();
      if(seekPreview.toggleWhileWaiting())desktopControls.render();
      else if(browserVideo.paused)tryVideoPlay(playingEpoch);else browserVideo.pause();
      return;
    }
  }
  if(event.key==='Escape' && desktopFullscreen && !nativeController?.active){
    event.preventDefault();
    toggleBrowserFullscreen(false);
  }
});
function playbackLabel(){
  if(nativeController?.active)return nativeController.label();
  const mode=desktopPlayback?.codec?`${codecLabel(desktopPlayback.codec)} 兼容播放`:
    desktopPlayback?.engine==='browser'?(appPlatform==='darwin'?'系统播放器':'浏览器解码播放'):$('mode').value==='compatible'?'H.264 兼容播放':'内置播放器';
  return mode+' · '+video.videoWidth+' × '+video.videoHeight;
}
let detailCard = null, playbackRecord = null, pendingResume = null;
let sniffedContainer = '', pictureTimer = null, pictureFrame = null, pictureSeen = false;
let historyLastSaved = 0, historyStamp = 0, historyWrite = Promise.resolve();
let historyItems = [], historyLoadSeq = 0;
const noSkip={enabled:true,intro:0,outro:0},skipCache=new Map();
let skipPrefs={...noSkip},introSkipped=false,skipBoundsWarned=false,playbackLive=null;
let settingsEditing=null,settingsData=null,settingsEditorSeq=0;
let originalIsHls=false;

function skipIdentity(record){return (record?.source || '')+'\0'+(record?.video_id || '');}
async function loadSkipSettings(record,epoch=playingEpoch){
  if(!record?.video_id)return;
  const key=skipIdentity(record);
  try{
    const data=skipCache.get(key) || await api('/api/playback-settings/get',{source:record.source || '',video_id:record.video_id});
    skipCache.set(key,data);
    if(epoch===playingEpoch)skipPrefs={...data.effective};
  }catch(error){if(epoch===playingEpoch){skipPrefs={...noSkip};note('播放设置读取失败：'+error.message);}}
}
function applySkips(){
  if(!playbackRecord || playbackRecord.kind==='embed' || playbackLive===true || !skipPrefs.enabled)return;
  const duration=video.duration;if(!Number.isFinite(duration) || duration<=0)return;
  const intro=Number(skipPrefs.intro)||0,outro=Number(skipPrefs.outro)||0;
  if(intro+outro>=duration){
    if(!skipBoundsWarned){skipBoundsWarned=true;status('片头片尾设置超过本集时长，本集暂不自动跳过。');}return;
  }
  if(!introSkipped && pendingResume===null){
    introSkipped=true;
    if(intro>0 && video.currentTime<intro-.25){video.currentTime=intro;status('已跳过片头 · '+clockTime(intro));}
  }
  if(outro>0 && !video.seeking && !video.paused && video.currentTime>=duration-outro)finishEpisode(true);
}
function finishEpisode(skipped=false){
  const record=playbackRecord,state=routeAttempt;
  if(!record?.started || record.completed || playbackLive===true || record.kind==='embed')return;
  if(record.kind==='source'){
    // The viewer may be browsing a different line. Only advance the active session.
    if(!currentRoute(state) || state.epoch!==playingEpoch || state.finished || state.switching || state.missing?.timer)return;
    const next=nextEpisode(state.line,state.entry);
    if(next){
      record.completed=true;
      $('line').value=String(lines.indexOf(state.line));selectEpisode(state.line,next);
      // resolveEpisode stops the current session and saves its completed history.
      return resolveEpisode(state.line,next);
    }
    $('resumeLine').hidden=true;
  }
  if(skipped){
    record.completed=true;
    video.pause();video.currentTime=video.duration;saveHistory();
    status('已跳过片尾，本集播放完成。');
  }else if(record.kind==='source'){
    record.completed=true;
    status('本集播放完成。');
  }
}
function hideEpisodeTooltip(){$('episodeTooltip').hidden=true;}
function showEpisodeTooltip(button,name){
  const tip=$('episodeTooltip');tip.textContent=name;tip.hidden=false;
  const rect=button.getBoundingClientRect(),width=tip.offsetWidth,height=tip.offsetHeight;
  tip.style.left=Math.max(10,Math.min(window.innerWidth-width-10,rect.left+(rect.width-width)/2))+'px';
  tip.style.top=(rect.top-height-8>=10?rect.top-height-8:rect.bottom+8)+'px';
}
async function openPlaybackSettings(){
  const seq=++settingsEditorSeq;hideEpisodeTooltip();
  const record=playbackRecord || detailCard;
  settingsEditing={source:record?.source || '',video_id:record?.video_id || '',title:record?.title || ''};
  $('skipScope').options[0].disabled=!settingsEditing.video_id;$('skipScope').value=settingsEditing.video_id?'video':'global';
  $('playbackSettingsDialog').showModal();audioSettings.update();$('playbackSettingsNotice').textContent='正在读取设置…';
  $('playbackSettingsSummary').textContent=settingsEditing.title || '设置所有视频默认的片头片尾时长';
  try{
    const data=await api('/api/playback-settings/get',settingsEditing);
    if(seq!==settingsEditorSeq)return;settingsData=data;fillSkipForm();
  }catch(error){if(seq===settingsEditorSeq)$('playbackSettingsNotice').textContent=error.message;}
}
function fillSkipForm(){
  if(!settingsData)return;
  const specific=$('skipScope').value==='video',data=specific?(settingsData.video || settingsData.global):settingsData.global;
  $('skipEnabled').checked=data.enabled;$('skipIntro').value=data.intro;$('skipOutro').value=data.outro;
  $('playbackSettingsNotice').textContent=playbackRecord?.kind==='embed'?'网页播放器不支持自动跳过，设置可用于其他播放线路。':
    specific && !settingsData.video?'当前影片尚未单独设置，正在使用全局默认值。':'';
}
async function updateActiveSkip(){
  skipCache.clear();introSkipped=false;skipBoundsWarned=false;
  const epoch=playingEpoch;
  if(playbackRecord){
    await loadSkipSettings(playbackRecord,epoch);
    if(epoch!==playingEpoch)return;
    if(playbackLive===null && originalIsHls && skipPrefs.enabled && (skipPrefs.intro || skipPrefs.outro)){
      try{const info=await api('/api/media-info',{media:original});if(epoch===playingEpoch)playbackLive=info.live;}
      catch{if(epoch===playingEpoch)playbackLive=true;}
    }
    if(epoch===playingEpoch)applySkips();
  }
}

function historySnapshot(){
  if(!playbackRecord?.started || playbackRecord.historyRemoved)return null;
  const duration=Number.isFinite(video.duration)?Math.max(0,video.duration):0;
  const embedded=playbackRecord.kind==='embed';
  return {...playbackRecord,position:embedded?0:playbackRecord.completed&&duration?duration:Math.max(0,video.currentTime || 0),
    duration:embedded?0:duration,mode:$('mode').value,
    event_at:historyStamp=Math.max(Date.now(),historyStamp+1)};
}
function saveHistory(keepalive=false){
  const snapshot=historySnapshot();if(!snapshot)return Promise.resolve();
  historyLastSaved=Date.now();
  if(keepalive){
    // A page-close request must never wait for an older foreground write.
    // That request may be stuck on a source or a disconnected local client,
    // while the keepalive request is already enough to persist this snapshot.
    fetch('/api/history',{method:'POST',headers:{'Content-Type':'application/json','X-TVBox-Token':token},
      body:JSON.stringify(snapshot),keepalive:true}).catch(()=>{});
    return Promise.resolve();
  }
  historyWrite=historyWrite.then(()=>api('/api/history',snapshot)).catch(error=>note('播放历史未保存：'+error.message));
  return historyWrite;
}
function resumeProgress(){
  if(pendingResume===null || !Number.isFinite(video.duration) || video.duration<=0)return;
  const position=pendingResume;pendingResume=null;
  if(position>0 && position<video.duration-1)video.currentTime=position;
}
function historyPosition(item){return item.duration>0 && item.position<item.duration-3 ? item.position : 0;}
function clockTime(seconds){
  const s=Math.max(0,Math.floor(seconds || 0)),m=Math.floor(s/60);
  return (m>=60?Math.floor(m/60)+':'+String(m%60).padStart(2,'0'):String(m))+':'+String(s%60).padStart(2,'0');
}
async function loadHistory(append=false){
  const seq=++historyLoadSeq,offset=append?historyItems.length:0;
  $('historyNotice').textContent='正在读取观看历史…';
  try{
    const result=await api('/api/history?limit=50&offset='+offset);
    if(seq!==historyLoadSeq)return;
    historyItems=append?[...historyItems,...result.items]:result.items;
    $('historyTotal').textContent=result.total+' 条记录';$('moreHistory').hidden=historyItems.length>=result.total;
    $('clearHistory').disabled=!result.total;$('historyNotice').textContent='';renderHistory();
  }catch(error){if(seq===historyLoadSeq)$('historyNotice').textContent='历史读取失败：'+error.message;}
}
function renderHistory(){
  if(!historyItems.length){$('historyList').replaceChildren(el('p','还没有观看记录，播放后会自动保存在这里。','history-empty'));return;}
  $('historyList').replaceChildren(...historyItems.map(item=>{
    const row=el('article',undefined,'history-row'),cover=el('div',undefined,'history-cover');
    if(validImage(item.cover)){const img=el('img');img.src=coverUrl(item.cover,item.source);img.alt='';img.loading='lazy';img.onerror=()=>{img.remove();cover.append(el('span','▶'));};cover.append(img);}
    else cover.append(el('span','▶'));
    const info=el('div',undefined,'history-info');info.append(el('strong',item.title || '未命名视频'),
      el('span',[item.source_name,item.flag,item.episode_name].filter(Boolean).join(' · ')),
      el('small',(item.duration?'已看 '+clockTime(item.position)+' / '+clockTime(item.duration):item.kind==='embed'?'网页播放 · 不提供观看进度':'已观看 · 暂无可续播进度')+' · '+new Date(item.updated_at*1000).toLocaleString('zh-CN')));
    if(item.duration){const track=el('div',undefined,'history-track'),fill=el('span');fill.style.width=Math.min(100,item.position/item.duration*100)+'%';track.append(fill);info.append(track);}
    const actions=el('div',undefined,'history-actions'),play=el('button',historyPosition(item)>0?'继续观看':'重新播放','primary-button');
    play.onclick=()=>resumeHistory(item).catch(error=>{note('历史播放失败：'+error.message);$('historyNotice').textContent=error.message;});
    const remove=el('button','删除','text-button');remove.onclick=async()=>{
      try{await removeHistory(item);
      }catch(error){$('historyNotice').textContent=error.message;}
    };
    actions.append(play,remove);row.append(cover,info,actions);return row;
  }));
}
function sameHistory(a,b){return a && b && a.source===b.source && (a.kind==='direct' || a.kind==='local' || !a.title?.trim() || !b.title?.trim()?a.video_id===b.video_id:a.title.trim()===b.title.trim());}
async function removeHistory(item){
  const record=playbackRecord;
  const suppress=record && (!item || sameHistory(record,item));
  if(suppress)record.historyRemoved=true;
  ++historyLoadSeq;
  try{
    await historyWrite;
    await api(item?'/api/history/delete':'/api/history/clear',item?{id:item.id}:{});
  }catch(error){
    if(suppress)record.historyRemoved=false;
    throw error;
  }
  await loadHistory();
}
async function resumeHistory(item){
  if(item.kind==='local'){await playLocal(item.video_id,item);$('historyDialog').close();return;}
  if(item.kind==='direct'){await playDirect(item.video_id,item);$('historyDialog').close();return;}
  if(!cfg.sources.some(s=>s.key===item.source))throw Error('此站源已移除，请先在源管理中恢复「'+item.source_name+'」。');
  const opened=await openDetail({vod_id:item.video_id,vod_name:item.title,vod_pic:item.cover,_sourceKey:item.source,_sourceName:cfg.sources.find(s=>s.key===item.source)?.name});
  if(!opened)return;
  let index=lines.findIndex(line=>line.flag===item.flag);
  if(index<0)index=lines.findIndex(line=>line.episodes.some(e=>e.id===item.episode_id));
  const line=lines[index],named=line?.episodes.filter(e=>e.name===item.episode_name) || [];
  const entry=line?.episodes.find(e=>e.id===item.episode_id) || (named.length===1?named[0]:
    line?.episodes.find((e,i)=>String(i)===item.episode_key && e.name===item.episode_name));
  $('historyDialog').close();
  if(!entry){status('原线路或集数已更新，请重新选择集数。');return;}
  $('line').value=String(index);selectEpisode(line,entry);
  $('mode').value=item.mode==='compatible' && !$('mode').options[1]?.disabled?'compatible':'original';
  await resolveEpisode(line,entry,item);
}
async function playDirect(url,saved=null){
  cancelRouteRetry();
  const selection=++episodeRequest;
  const result=await api('/api/direct',{url});
  if(selection!==episodeRequest)return;
  let title='链接播放';
  try{title=decodeURIComponent(new URL(url).pathname.split('/').pop()).replace(/\.(mp4|m3u8|mpd|webm|mkv|mov)$/i,'') || title;}catch{}
  const record={source:'',source_name:'链接播放',video_id:url,title,cover:'',flag:'',episode_id:url,episode_name:'正片',kind:'direct'};
  await openStandalone(result.url,record,saved);
}
async function playLocal(path,saved=null){
  if(!desktopPlaybackEnabled())throw Error('请在桌面版打开本地文件');
  const fromDialog=$('directDialog').open;
  const result=await api('/api/native/local',path?{path}:{pick:true});
  if(result.canceled || (fromDialog && !$('directDialog').open))return;
  cancelRouteRetry();episodeRequest++;
  const record={source:'',source_name:'本地文件',video_id:result.url,title:result.title,cover:'',flag:'',episode_id:result.url,episode_name:'',kind:'local'};
  $('directDialog').close();
  await openStandalone(result.url,record,saved);
}
async function openStandalone(url,record,saved){
  ++detailRequest;detailController?.abort();
  original=url;$('title').textContent=record.title;$('playingSource').textContent=record.source_name;$('description').textContent='';$('detail').hidden=true;detailCard=null;refreshFavorite();
  if(saved)$('mode').value=saved.mode==='compatible' && !$('mode').options[1]?.disabled?'compatible':'original';
  showPlayer();await startMode(record,saved?historyPosition(saved):0);
}

let recentSearches=[],searchHistorySeq=0,searchHistoryWrite=Promise.resolve();
function renderSearchHistory(){
  $('searchHistoryList').replaceChildren(...recentSearches.map(keyword=>{
    const item=el('span',undefined,'search-history-item');
    const button=el('button',keyword,'search-history-chip');button.type='button';button.onclick=()=>submitSearch(keyword);
    const remove=el('button','×','search-history-remove');remove.type='button';
    remove.title='删除这条记录';remove.setAttribute('aria-label','删除搜索记录 '+keyword);
    remove.onclick=()=>writeSearchHistory('/api/search-history/delete',{keyword});
    item.append(button,remove);return item;
  }));
  $('clearSearchHistory').disabled=!recentSearches.length;
  $('searchHistoryNotice').textContent=recentSearches.length?'':'还没有搜索记录';
}
function writeSearchHistory(path,body){
  const seq=++searchHistorySeq;
  searchHistoryWrite=searchHistoryWrite.then(()=>api(path,body)).then(data=>{
    if(seq===searchHistorySeq){recentSearches=data.items;renderSearchHistory();}
  }).catch(error=>{if(seq===searchHistorySeq)$('searchHistoryNotice').textContent='搜索记录保存失败：'+error.message;});
  return searchHistoryWrite;
}
async function openSearchHistory(){
  if(!$('searchHistoryPanel').hidden)return;
  $('searchHistoryPanel').hidden=false;const seq=++searchHistorySeq;
  try{await searchHistoryWrite;const data=await api('/api/search-history');if(seq===searchHistorySeq){recentSearches=data.items;renderSearchHistory();}}
  catch(error){if(seq===searchHistorySeq)$('searchHistoryNotice').textContent=error.message;}
}
function submitSearch(value){
  const keyword=value.trim();if(!keyword || keyword.length>200)return;
  $('keyword').value=keyword;$('searchHistoryPanel').hidden=true;
  writeSearchHistory('/api/search-history',{keyword});selectView('search',{keyword});
}
$('keyword').addEventListener('focus',openSearchHistory);
$('keyword').addEventListener('click',openSearchHistory);
$('keyword').addEventListener('keydown',event=>{if(event.key==='Escape')$('searchHistoryPanel').hidden=true;});
$('keyword').addEventListener('input',()=>{$('searchHistoryPanel').hidden=true;});
document.addEventListener('keydown',event=>{
  if(event.isComposing || event.defaultPrevented || event.altKey || !$('playerSection').hidden || document.querySelector('dialog[open]'))return;
  const shortcut=(event.metaKey || event.ctrlKey) && event.key.toLowerCase()==='k';
  if(!shortcut && (event.key!=='/' || event.metaKey || event.ctrlKey || /INPUT|TEXTAREA|SELECT/.test(event.target.tagName) || event.target.isContentEditable))return;
  event.preventDefault();
  closeCategoryPicker();closeSourcePicker();
  $('keyword').focus();$('keyword').select();
});
$('clearSearchHistory').onclick=()=>writeSearchHistory('/api/search-history/clear',{});
document.addEventListener?.('pointerdown',event=>{if(!$('searchBox').contains(event.target))$('searchHistoryPanel').hidden=true;});

let favoriteState=null,favoriteSeq=0,favoriteItems=[],favoritesSeq=0;
function renderFavoriteButton(){
  const button=$('favoriteToggle');button.hidden=!detailCard;button.disabled=!favoriteState || favoriteState.busy;
  button.textContent=favoriteState?.saved?'★ 已收藏':'☆ 收藏';button.setAttribute('aria-pressed',String(Boolean(favoriteState?.saved)));
}
async function refreshFavorite(){
  const card=detailCard,seq=++favoriteSeq;favoriteState=null;renderFavoriteButton();if(!card)return;
  try{const state=await api('/api/favorites/check',{source:card.source,video_id:card.video_id});
    if(seq===favoriteSeq){favoriteState=state;renderFavoriteButton();}}
  catch(error){if(seq===favoriteSeq){$('favoriteToggle').textContent='重试收藏';$('favoriteToggle').disabled=false;note('收藏状态读取失败：'+error.message);}}
}
$('favoriteToggle').onclick=async()=>{
  if(!detailCard || favoriteState?.busy)return;
  if(!favoriteState){await refreshFavorite();return;}
  const card={...detailCard},seq=favoriteSeq,state=favoriteState;state.busy=true;renderFavoriteButton();
  try{const result=state.saved?await api('/api/favorites/delete',{id:state.id}):await api('/api/favorites',card);
    if(seq===favoriteSeq)favoriteState=state.saved?{id:state.id,saved:false}:result;
  }catch(error){if(seq===favoriteSeq)note('收藏操作失败：'+error.message);}
  finally{if(seq===favoriteSeq){favoriteState.busy=false;renderFavoriteButton();}}
};
async function loadFavorites(append=false){
  const seq=++favoritesSeq,offset=append?favoriteItems.length:0;$('favoritesNotice').textContent='正在读取收藏…';
  try{const data=await api('/api/favorites?limit=50&offset='+offset);if(seq!==favoritesSeq)return;
    favoriteItems=append?[...favoriteItems,...data.items]:data.items;$('favoritesTotal').textContent=data.total+' 部影片';
    $('moreFavorites').hidden=favoriteItems.length>=data.total;$('favoritesNotice').textContent='';renderFavorites();
  }catch(error){if(seq===favoritesSeq)$('favoritesNotice').textContent=error.message;}
}
function renderFavorites(){
  if(!favoriteItems.length){$('favoritesList').replaceChildren(el('p','还没有收藏，在影片详情中点击「☆ 收藏」即可添加。','history-empty'));return;}
  $('favoritesList').replaceChildren(...favoriteItems.map(item=>{
    const row=el('article',undefined,'history-row'),cover=el('div',undefined,'history-cover');
    if(validImage(item.cover)){const img=el('img');img.src=coverUrl(item.cover,item.source);img.alt='';img.loading='lazy';img.onerror=()=>{img.remove();cover.append(el('span','▶'));};cover.append(img);}else cover.append(el('span','★'));
    const info=el('div',undefined,'history-info');info.append(el('strong',item.title || '未命名影片'),el('span',item.source_name),el('small','收藏于 '+new Date(item.updated_at*1000).toLocaleDateString('zh-CN')));
    const actions=el('div',undefined,'history-actions'),open=el('button','查看影片','primary-button'),remove=el('button','取消收藏','text-button');
    open.onclick=async()=>{
      if(!cfg.sources.some(s=>s.key===item.source)){$('favoritesNotice').textContent='此站源已移除，请先在源管理中恢复「'+item.source_name+'」。';return;}
      open.disabled=true;
      try{const opened=await openDetail({vod_id:item.video_id,vod_name:item.title,vod_pic:item.cover,_sourceKey:item.source,_sourceName:item.source_name});
        if(opened)$('favoritesDialog').close();else $('favoritesNotice').textContent=$('notice').textContent || '影片加载失败，请重试。';}
      finally{open.disabled=false;}
    };
    remove.onclick=async()=>{remove.disabled=true;try{await api('/api/favorites/delete',{id:item.id});
      if(detailCard?.source===item.source && detailCard?.video_id===item.video_id)await refreshFavorite();await loadFavorites();
    }catch(error){$('favoritesNotice').textContent=error.message;}finally{remove.disabled=false;}};
    actions.append(open,remove);row.append(cover,info,actions);return row;
  }));
}
$('favoritesOpen').onclick=()=>{$('favoritesDialog').showModal();loadFavorites();};
$('closeFavorites').onclick=()=>$('favoritesDialog').close();
$('moreFavorites').onclick=()=>loadFavorites(true);

async function api(path, body, signal) {
  const options = body ? {method:'POST', headers:{'Content-Type':'application/json','X-TVBox-Token':token}, body:JSON.stringify(body)} : {};
  if(signal)options.signal=signal;
  let response;
  try{response=await fetch(path, options);}
  catch(error){if(signal?.aborted)throw error;throw Error(mobileViewer?'与电脑的连接中断，请确认仍连接同一 Wi-Fi，并保持电脑应用运行。':'本机播放服务连接中断，请重新打开应用。');}
  if (path === '/api/search' && response.ok) return response.body;
  let data;
  try{data=await response.json();}
  catch{throw Error('服务响应无效（HTTP '+response.status+'），请刷新页面后重试。');}
  if(mobileViewer && (response.status===401 || (response.status===403 && data.error==='请重新打开应用或登录'))){cancelRouteRetry();window.location.assign('/login');throw Error('请重新登录');}
  if (!response.ok || data.error) {const error=Error(data.error || '请求失败');error.code=data.code || '';throw error;}
  return data;
}
function note(text) { $('notice').textContent = text || ''; }
function status(text) { $('status').textContent = text; }
function el(tag, text, className) {
  const n = document.createElement(tag);
  if (text !== undefined) n.textContent = text;
  if (className) n.className = className;
  return n;
}
function rememberSource(key) { try { localStorage.setItem('tvbox-source', key); } catch {} }
function rememberedSource() { try { return localStorage.getItem('tvbox-source'); } catch { return null; } }
function flagOff(value) { return /^(0|false)$/i.test(String(value)); }
function sourceUnavailable(s) { return ['jar','unsupported'].includes(s.type); }
function isSourceEnabled(s) { return !sourceUnavailable(s) && !flagOff(s.enabled); }
function sourceName() { const s=cfg.sources.find(s=>s.key===source); return s?.name || s?.key || '我的视频源'; }
async function init() {
  const data = await api('/api/config');
  token = data.token; cfg = data.config; cfg.parsers ||= [];
  window.__yingshiToken = token;
  subscription=data.subscription || {enabled:false,url:'',last_success:0,error:''};
  mobileViewer=Boolean(data.mobile_viewer);
  bufferMultiplier=data.buffer_multiplier || 1;
  $('bufferMultiplier').value=String(bufferMultiplier);
  $('bufferMultiplier').disabled=mobileViewer;
  appPlatform=data.platform || '';
  if(data.desktop && !mobileViewer && window.desktopApp?.updates)runUpdate('check');
  const localEnabled=desktopPlaybackEnabled() && data.desktop && ['darwin','windows'].includes(appPlatform);
  $('localOpen').hidden=$('openLocal').hidden=!localEnabled;
  if(localEnabled){
    $('directLabel').textContent='视频链接或本地文件路径';
    $('directUrl').placeholder='粘贴视频网址、完整路径或 file:/// 地址';
  }
  document.body?.classList.toggle('mobile-viewer',mobileViewer);
  $('mobileLogout').hidden=!mobileViewer;
  $('playerDownloads').hidden=$('downloadsOpen').hidden=mobileViewer;
  if(!mobileViewer)refreshDownloads();
  for(const id of ['settings','advanced','sourceManage','footerSources'])if($(id))$(id).hidden=mobileViewer;
  sourceDirectory=data.source_directory || '';
  $('quitApp').hidden=!data.desktop || appPlatform==='darwin';
  $('mode').options[1].disabled = !data.ffmpeg;
  applyPlaybackPolicy();
  $('capability').textContent = desktopPlaybackEnabled() || desktopShell?'内置播放器':video.canPlayType('video/mp4; codecs="hvc1.1.6.L153.B0"') ? '支持 HEVC 播放' : '可切换 H.264 兼容播放';
  source = rememberedSource() || 'rebo';
  fillSources();
}
function fillSourceOptions(preferred) {
  const enabled = cfg.sources.filter(isSourceEnabled);
  $('source').replaceChildren(...enabled.map(s => {
    const o = el('option', s.name || s.key); o.value = s.key; return o;
  }));
  $('source').value = enabled.some(s => s.key === preferred) ? preferred : enabled[0]?.key || '';
}
function fillSources(preferred = source) {
  pageCache.clear();
  fillSourceOptions(preferred);
  loadSource();
}
function renderSourcePicker(){
  const enabled = cfg.sources.filter(isSourceEnabled);
  $('sourceName').textContent=enabled.length?sourceName():'未连接';
  $('sourceTrigger').disabled=mobileViewer && !enabled.length;
  $('sourcePickerCount').textContent=enabled.length+' 个片源';
  const keyword=$('sourceSearch').value.trim().toLowerCase();
  const matches=enabled.filter(s=>(s.name || s.key).toLowerCase().includes(keyword));
  $('sourceChoices').replaceChildren(...matches.map(s=>{
    const button=el('button',undefined,'source-choice');button.type='button';
    const active=s.key===source;button.classList.toggle('selected',active);button.setAttribute('aria-pressed',String(active));
    button.append(el('span',(s.name || s.key).slice(0,1),'source-monogram'),el('span',s.name || s.key,'source-choice-name'),el('span',active?'✓':'','source-choice-check'));
    button.onclick=()=>{closeSourcePicker();$('source').value=s.key;browse();loadSource();};return button;
  }));
  $('sourceNoResults').hidden=matches.length>0;
}
function closeSourcePicker(){ $('sourcePanel').hidden=true;$('sourceTrigger').setAttribute('aria-expanded','false'); }
$('sourceTrigger').onclick=()=>{
  if(!source){openSources();return;}
  if(!$('sourcePanel').hidden){closeSourcePicker();return;}
  $('sourceSearch').value='';renderSourcePicker();$('sourcePanel').hidden=false;
  $('sourceTrigger').setAttribute('aria-expanded','true');$('sourceSearch').focus();
};
$('sourceSearch').oninput=renderSourcePicker;
$('sourceManage').onclick=()=>{closeSourcePicker();openSources();};
$('sourcePanel').onkeydown=event=>{
  if(event.key==='Escape'){event.preventDefault();closeSourcePicker();$('sourceTrigger').focus();}
  const choices=[...$('sourceChoices').children],index=choices.indexOf(event.target);
  if(event.key==='Enter' && event.target===$('sourceSearch') && !event.isComposing && choices.length===1){event.preventDefault();choices[0].click();}
  if(choices.length && (event.key==='ArrowDown' || event.key==='ArrowUp')){
    event.preventDefault();
    choices[index<0?(event.key==='ArrowDown'?0:choices.length-1):(index+(event.key==='ArrowDown'?1:-1)+choices.length)%choices.length].focus();
  }
};
document.addEventListener?.('click',event=>{
  if(!$('sourcePicker').contains(event.target))closeSourcePicker();
  if(!$('categoryPicker').contains(event.target))closeCategoryPicker();
});
async function loadSource() {
  cancelPrefetch();
  closeCategoryPicker();$('categorySearch').value='';
  if (!$('playerSection').hidden) stop();
  $('playerSection').hidden = true;
  source = $('source').value;
  renderSourcePicker();
  rememberSource(source);
  classes = []; filters = {};
  $('categories').replaceChildren(); $('filters').replaceChildren();
  page = 1; view = {action:'home', params:{}};
  renderCategories();
  await load();
}
// Next-page prefetch: while a list page is on screen the following page is
// requested in the background, so paging feels instant when the source is slow.
const pageCache = new Map();
function pageCacheKey(s, action, params, pg) { return [s, action, JSON.stringify(params || {}), pg].join('\0'); }
function cachedPage(key){
  const item=pageCache.get(key);
  if(item && performance.now()-item.time<60000)return item.data;
  pageCache.delete(key);
}
function cachePage(key,data){
  if(!data.list?.length || data.msg)return;
  pageCache.delete(key);
  while(pageCache.size>=6)pageCache.delete(pageCache.keys().next().value);
  pageCache.set(key,{data,time:performance.now()});
}
function prefetchPage(s, action, params, pg) {
  const key = pageCacheKey(s, action, params, pg);
  if (cachedPage(key) || prefetch?.key===key) return;
  cancelPrefetch();
  const controller = new AbortController();
  const pending = api('/api/query', { source: s, action, params: { ...params, pg } }, controller.signal);
  prefetch={key,pending,controller};
  pending.then(data=>{
    if(prefetch?.pending===pending)cachePage(key,data);
  }).catch(()=>{}).finally(()=>{if(prefetch?.pending===pending)prefetch=null;});
}
function loadingCards(){
  const list=$('list');
  if(list.querySelector('.loading-card'))return;
  list.replaceChildren(...Array.from({length:8},()=>{
    const placeholder=el('div',undefined,'loading-card');
    placeholder.setAttribute('aria-hidden','true');
    return placeholder;
  }));
}
async function load(refresh=false) {
  const seq = ++request, s = source;
  detailController?.abort();
  listController?.abort();
  const cacheKey = pageCacheKey(s,view.action,view.params,page);
  if(refresh===true)pageCache.clear();
  const next=refresh!==true && prefetch?.key===cacheKey?prefetch:null;
  if(next)prefetch=null;else cancelPrefetch();
  const controller = listController = next?.controller || new AbortController();
  searchState?.controller?.abort();
  const welcome=!source && view.action==='home';
  $('welcome').hidden=!welcome;
  $('welcomeText').textContent=mobileViewer?'请在电脑端添加片源，也可以直接播放视频链接。':cfg.sources.length?'暂时没有可用片源，请在片源管理中启用或添加。':'添加片源，或粘贴视频链接直接播放。';
  $('highlights').hidden=true;
  $('home').setAttribute('aria-current',view.action==='home'?'page':'false');
  note(''); $('list').replaceChildren();$('count').textContent='';
  $('list').setAttribute('aria-busy',String(Boolean(source)));
  $('catalog').classList.toggle('catalog-home', view.action === 'home');
  $('listTitle').textContent = view.action === 'search' ? '搜索结果 · '+view.params.keyword : view.action === 'category' ? (classes.find(c => String(c.type_id) === String(view.params.tid))?.type_name || '分类内容') : '为你推荐';
  $('page').textContent = page;
  $('prev').disabled = true; $('next').disabled = true;
  if (view.action === 'search') return searchAll(seq);
  searchState = null; $('searchSources').hidden = true;$('searchSources').replaceChildren();
  if (!source) {
    $('count').textContent='';
    note('');
    return;
  }
  const indicator=setTimeout(()=>{
    if(seq!==request)return;
    note('正在加载 '+sourceName()+'…');loadingCards();
  },180);
  try {
    const query=()=>api('/api/query', {source:s, action:view.action, params:{...view.params, pg:page}}, controller.signal);
    const data = await (cachedPage(cacheKey) || (next?next.pending.catch(error=>{
      if(controller.signal.aborted)throw error;
      return query();
    }):query()));
    if (seq !== request) return;
    if(view.action==='category')cachePage(cacheKey,data);
    if (data.class) {
      // Keep the category bar consistent with the content being shown: a
      // category reply may carry a different class list than the one the user
      // clicked, which made the highlighted tab disagree with the list.
      const requested = view.action === 'category' ? String(view.params.tid) : null;
      const incoming = data.class;
      if (!requested || incoming.some(c => String(c.type_id) === requested)) {
        classes = incoming; filters = data.filters || {}; renderCategories();
      }
    }
    let items = data.list || [], message = data.msg || '', paging = data;
    // Sources with categories but no homepage use their first category as recommendations.
    if (view.action === 'home' && !items.length && !message && classes.length) {
      try {
        paging = await api('/api/query', {source:s, action:'category', params:{tid:String(classes[0].type_id), pg:1}},controller.signal);
        if (seq !== request) return;
        items = paging.list || []; message = paging.msg || '';
      } catch (e) { message = e.message; }
    }
    if (seq !== request) return;
    if(view.action==='home')showHighlights(items);
    renderCards(items); $('count').textContent = items.length ? items.length+' 部内容' : '';
    note(message);
    $('prev').disabled = page <= 1 || view.action === 'home';
    $('next').disabled = view.action === 'home' || !items.length || (paging.pagecount !== undefined && page >= Number(paging.pagecount));
    if (view.action === 'category' && !$('next').disabled) prefetchPage(s, view.action, view.params, page + 1);
  } catch (e) {
    if (seq !== request || controller.signal.aborted || e.name === 'AbortError') return;
    note(e.message); renderCards([]);
    $('prev').disabled=page<=1;
  } finally {
    clearTimeout(indicator);
    if(seq===request)$('list').setAttribute('aria-busy','false');
  }
}
function isSearchable(s) {
  return isSourceEnabled(s) && !flagOff(s.searchable);
}
async function searchAll(seq) {
  const keyword=view.params.keyword;
  const selected=searchState?.keyword===keyword ? searchState.filter : '';
  const previous=new Map((searchState?.keyword===keyword ? searchState.slots : []).map(slot=>[slot.source.key,slot]));
  const entries=cfg.sources.filter(isSearchable);
  const state={seq,keyword,page,filter:selected,done:0,controller:new AbortController(),slots:entries.map(source=>{
    const prev=previous.get(source.key), lastPage=prev?.lastPage;
    // With a source filter active, paging only re-searches that source and
    // keeps the other sources' results on screen.
    const filtered=Boolean(selected) && source.key!==selected;
    const skip=lastPage<page || filtered;
    return {source,items:filtered&&prev?prev.items:[],status:skip?(filtered && prev?.error?'error':'done'):'pending',
      more:filtered&&prev?prev.more:false,error:filtered&&prev?prev.error:'',lastPage:skip?lastPage:undefined};
  })};
  const pending=new Map(state.slots.filter(slot=>slot.status==='pending').map(slot=>[slot.source.key,slot]));
  previous.clear();
  state.results=state.slots.flatMap(slot=>slot.items);
  state.done=state.slots.length-pending.size;
  searchState=state;
  $('searchSources').hidden=false;
  $('listTitle').textContent='全站搜索 · '+keyword;
  renderSearchResults(state);
  if (!pending.size) return;

  let reader;
  try {
    const stream=await api('/api/search',{keyword,pg:state.page,sources:[...pending.keys()],cards:true},state.controller.signal);
    reader=stream.getReader();
    const decoder=new TextDecoder();
    let buffer='';
    while (seq===request) {
      const {value,done}=await reader.read();
      if (seq!==request) return;
      if (done) break;
      const lines=(buffer+decoder.decode(value,{stream:true})).split('\n');
      buffer=lines.pop();
      let changed=false;
      for (const line of lines) {
        if (!line.trim()) continue;
        const event=JSON.parse(line), slot=pending.get(event.source);
        if (!slot) continue;
        const result=event.result;
        if (Array.isArray(result?.list)) {
          slot.items=result.list.filter(x=>x&&typeof x==='object');
          for(const item of slot.items){
            item._sourceKey=slot.source.key;
            item._sourceName=slot.source.name || slot.source.key;
            state.results.push(item);
          }
          const total=Number(result.pagecount);
          slot.more=Number.isFinite(total)&&total>0 ? state.page<total : slot.items.length>0;
          if (!slot.more) slot.lastPage=state.page;
          slot.error=result.msg || '';
        } else {
          slot.error=event.error || result?.msg || '站源未返回搜索列表';
        }
        slot.status=slot.error?'error':'done';
        pending.delete(event.source);
        state.done++;
        changed=true;
      }
      if (changed) renderSearchResults(state);
    }
    if (pending.size) throw Error('搜索连接中断，请重试');
  } catch (error) {
    if (seq!==request) return;
    for (const slot of pending.values()) {
      slot.status='error';
      slot.error=error.message;
      state.done++;
    }
    renderSearchResults(state);
  } finally {
    // Cancelling also releases the connection if parsing failed mid-stream.
    if (reader) reader.cancel().catch(()=>{});
  }
}

function renderSearchResults(state) {
  if(state!==searchState || state.seq!==request)return;
  const selected=state.slots.find(s=>s.source.key===state.filter);
  const all=state.results,visible=selected?selected.items:all;
  const waiting=selected?selected.status==='pending':state.done<state.slots.length;
  $('list').setAttribute('aria-busy',String(waiting && !visible.length));
  $('count').textContent=all.length+' 条结果 · '+state.slots.filter(s=>s.items.length).length+' 个来源';
  if(!state.chips){
    state.chips=['',...state.slots.map(s=>s.source.key)].map(key=>{
      const b=el('button',undefined,'search-source-chip');b.type='button';
      b.onclick=()=>{state.filter=key;renderSearchResults(state);};
      return b;
    });
    $('searchSources').replaceChildren(...state.chips);
  }
  state.chips.forEach((button,i)=>{
    const slot=state.slots[i-1], pending=slot?.status==='pending';
    const label=slot?(slot.source.name || slot.source.key)+' · '+(pending?'搜索中':slot.status==='error'?'异常':slot.items.length):'全部来源 · '+all.length;
    if(button.textContent!==label)button.textContent=label;
    button.classList.toggle('active',state.filter===(slot?.source.key || ''));
    button.classList.toggle('pending',pending);
    button.setAttribute('aria-pressed',String(button.classList.contains('active')));
    button.title=slot?.error || label;
  });
  // Keep the first posters in place as slower sources finish. Avoid
  // allocating a new grid and restarting image loads for each response.
  if(state.displayed===state.filter && state.rendered){
    if(visible.length>state.rendered)renderCards(visible.slice(state.rendered),true);
  }else renderCards(visible);
  state.displayed=state.filter;state.rendered=visible.length;
  const failed=state.slots.filter(s=>s.status==='error').length;
  const progress=state.done<state.slots.length?'正在搜索 · '+state.done+' / '+state.slots.length+' 个片源':'';
  const message=!state.slots.length?'没有参与搜索的站源，请在源管理中开启「参与全站搜索」。':
    selected?.error || [progress,failed?failed+' 个片源未正常返回，点击对应片源查看详情。':''].filter(Boolean).join(' · ');
  if(!detailController)note(message);
  $('prev').disabled=state.page<=1;
  $('next').disabled=waiting || !(selected?selected.more:state.slots.some(s=>s.more));
}
function renderCategories() {
  const channels=$('categories'), hadFocus=channels.contains(document.activeElement);
  const tabs=document.createDocumentFragment();
  const home = el('button','精选'); home.type = 'button';
  home.onclick = () => selectView('home',{});
  tabs.append(home);
  let active=view.action==='home'?home:null;
  for (const c of classes) {
    const id=String(c.type_id), name=String(c.type_name || id);
    const button=el('button',name);
    button.type='button';
    button.title=name;
    if(view.action==='category' && String(view.params.tid)===id)active=button;
    button.onclick=()=>selectView('category',{tid:id,extend:{}});
    tabs.append(button);
  }
  if(active){
    active.classList.add('active');
    active.setAttribute('aria-current','true');
  }
  $('categoryTrigger').hidden=!classes.length;
  channels.replaceChildren(tabs);
  if(active){
    const rail=channels.getBoundingClientRect(), tab=active.getBoundingClientRect();
    channels.scrollLeft+=Math.min(0,tab.left-rail.left)+Math.max(0,tab.right-rail.right);
    if(hadFocus)active.focus({preventScroll:true});
  }
  if(!$('categoryPanel').hidden)renderCategoryPicker();
}
function renderCategoryPicker(){
  const entries=[{type_id:null,type_name:'精选'},...classes];
  const keyword=$('categorySearch').value.trim().toLowerCase();
  const matches=entries.filter(c=>String(c.type_name || '').toLowerCase().includes(keyword));
  $('categoryCount').textContent=entries.length+' 个频道';
  const choices=$('categoryChoices'), options=document.createDocumentFragment();
  for(const c of matches){
    const button=el('button',undefined,'category-choice');button.type='button';
    const active=c.type_id===null?view.action==='home':view.action==='category' && String(view.params.tid)===String(c.type_id);
    button.classList.toggle('selected',active);button.setAttribute('aria-pressed',String(active));
    button.append(el('span',c.type_name,'category-choice-name'),el('span',active?'✓':'','source-choice-check'));
    button.onclick=()=>{
      closeCategoryPicker();$('categoryTrigger').focus();
      selectView(c.type_id===null?'home':'category',c.type_id===null?{}:{tid:String(c.type_id),extend:{}});
    };
    options.append(button);
  }
  choices.replaceChildren(options);
  choices.scrollTop=0;
  $('categoryNoResults').hidden=matches.length>0;
}
function closeCategoryPicker(){
  $('categoryPanel').hidden=true;$('categoryTrigger').setAttribute('aria-expanded','false');
}
$('categoryTrigger').onclick=()=>{
  if(!$('categoryPanel').hidden){closeCategoryPicker();return;}
  closeSourcePicker();$('categorySearch').value='';renderCategoryPicker();
  $('categoryPanel').hidden=false;$('categoryTrigger').setAttribute('aria-expanded','true');$('categorySearch').focus();
};
$('categorySearch').oninput=renderCategoryPicker;
$('categoryPanel').onkeydown=event=>{
  if(event.key==='Escape'){event.preventDefault();closeCategoryPicker();$('categoryTrigger').focus();}
  const choices=[...$('categoryChoices').children],index=choices.indexOf(event.target);
  if(event.key==='ArrowDown' || event.key==='ArrowUp'){
    event.preventDefault();
    choices[index<0?(event.key==='ArrowDown'?0:choices.length-1):(index+(event.key==='ArrowDown'?1:-1)+choices.length)%choices.length]?.focus();
  }
};
function selectView(action, params) {
  cancelPrefetch();
  closeCategoryPicker();
  if (!$('playerSection').hidden) stop();
  view = {action,params}; page = 1;
  renderCategories(); renderFilters();
  $('playerSection').hidden = true;
  load();
}
function renderFilters() {
  $('filters').replaceChildren();
  if (view.action !== 'category') return;
  for (const f of filters[view.params.tid] || []) {
    const s = el('select'); s.setAttribute('aria-label',f.name || f.key);
    for (const v of f.value || []) { const o = el('option',(f.name || f.key)+' · '+v.n); o.value = v.v; s.append(o); }
    s.onchange = () => { view.params.extend[f.key] = s.value; page = 1; load(); };
    $('filters').append(s);
  }
}
function validImage(url) { return /^(?:https?:\/\/|\/)/i.test(url || ''); }
function coverUrl(url,key=source){return '/api/image?source='+encodeURIComponent(key || '')+'&url='+encodeURIComponent(url || '');}
function renderCards(items,append=false) {
  if (!items.length) {
    if($('list').getAttribute('aria-busy')==='true' && view.action==='search'){loadingCards();return;}
    const blank = el('div',undefined,'empty-state');
    const noSource = !source && view.action === 'home';
    const symbol = el('span', '▷', 'empty-symbol');
    symbol.setAttribute('aria-hidden', 'true');
    blank.append(symbol);
    blank.append(el('strong',view.action === 'search' ? '此页没有找到相关影片' : noSource ? '片库尚未连接' : '还没有加载到影片'));
    if(view.action==='search' && searchState?.filter && searchState.results.length){
      const all=el('button','查看全部来源');
      all.onclick=()=>searchState.chips[0].click();
      blank.append(all);
    }
    if (!noSource || !mobileViewer) {
      const button = el('button', noSource ? '打开源管理' : '重新加载');
      button.onclick = noSource?openSources:()=>load(true);
      blank.append(button);
    }
    $('list').replaceChildren(blank);
    return;
  }
  const cards=document.createDocumentFragment();
  for(const x of items){
    const b = el('button',undefined,'card'); const poster = el('div',undefined,'poster');
    if (validImage(x.vod_pic)) {
      const img = el('img'); img.loading='lazy';img.decoding='async';img.alt=''; img.onerror=()=>{img.remove();poster.classList.add('missing-cover');};img.src=coverUrl(x.vod_pic,x._sourceKey || source);poster.append(img);
    }
    poster.append(el('span',x.vod_remarks || x.vod_year || '精选推荐','poster-caption'));
    if (/4k|2160|蓝光/i.test(x.vod_remarks || '')) poster.append(el('span','超清','poster-badge'));
    b.append(poster,el('strong',x.vod_name || '未命名'),el('span',x.vod_actor || [x.vod_year,x.vod_area,x.type_name].filter(Boolean).join(' · ') || '点击查看详情','card-subtitle'));
    if(x._sourceName)b.append(el('span',x._sourceName,'card-source'));
    b.title=x.vod_name || '';
    b.onclick=()=>openDetail(x,b); cards.append(b);
  }
  if(append)$('list').append(cards);else $('list').replaceChildren(cards);
}
let browseY=0;
function showPlayer() {
  if($('playerSection').hidden)browseY=window.scrollY;
  $('playerSection').hidden=false;
  $('searchHistoryPanel').hidden=true;
  closeSourcePicker();closeCategoryPicker();
  window.scrollTo(0,0);
}
$('startEpisode').onclick=()=>{
  const line=lines[Number($('line').value)],entry=line?.episodes[0];
  if(entry){selectEpisode(line,entry);resolveEpisode(line,entry);}
};
async function openDetail(card,button) {
  if(button?.getAttribute('aria-busy')==='true')return;
  cancelRouteRetry();episodeRequest++;
  cancelPrefetch();
  const s=card._sourceKey || source, detailSeq=++detailRequest, context=request;
  detailController?.abort();
  const controller = detailController = new AbortController();
  button?.setAttribute('aria-busy','true');
  note('正在加载 '+(card._sourceName || sourceName())+' 的详情…');
  try {
    const d=await api('/api/query',{source:s,action:'detail',params:{id:String(card.vod_id)}},controller.signal);
    if(detailSeq!==detailRequest || context!==request)return;
    const v=d.list?.[0]; if(!v)throw Error(d.msg || '没有详情');
    await stop(); original='';
    if(detailSeq!==detailRequest || context!==request)return;
    detailCard={video_id:String(card.vod_id),title:v.vod_name || card.vod_name || '未命名视频',cover:v.vod_pic || card.vod_pic || '',
      source:s,source_name:cfg.sources.find(x=>x.key===s)?.name || card._sourceName || s};
    refreshFavorite();
    $('title').textContent=v.vod_name || card.vod_name;
    $('playingSource').textContent='当前播放源 · '+(card._sourceName || cfg.sources.find(x=>x.key===s)?.name || s);
    $('description').textContent=new DOMParser().parseFromString(v.vod_content || v.vod_blurb || '','text/html').body.textContent;
    $('detail').hidden=false;
    const names=(v.vod_play_from || '默认线路').split('$$$');
    lines=(v.vod_play_url || '').split('$$$').map((list,i)=>({flag:names[i] || '线路 '+(i+1),source:s,episodes:list.split('#').filter(Boolean).map(item=>{const p=item.indexOf('$');return {name:p<0?'正片':item.slice(0,p),id:p<0?item:item.slice(p+1)};})}));
    $('line').replaceChildren(...lines.map((line,i)=>{const o=el('option',line.flag);o.value=i;return o;}));
    episode=null;episodePage=0;renderEpisodes(); note('');
    const poster=detailCard.cover;
    if(validImage(poster))browserVideo.poster=coverUrl(poster,s);
    browserVideo.controls=false;
    $('startEpisode').hidden=!lines[0]?.episodes.length;
    status(lines[0]?.episodes.length?'选择线路和集数，即可开始观看':'这条线路暂无可播放的集数');
    showPlayer();return true;
  } catch(e) { if(!controller.signal.aborted && detailSeq===detailRequest && context===request)note(e.message); }
  finally {
    button?.removeAttribute('aria-busy');
    if(detailController===controller)detailController=null;
  }
}
function selectEpisode(line,entry){
  $('resumeLine').hidden=true;
  episode=entry;episodePage=Math.floor(line.episodes.indexOf(entry)/EPISODES_PER_PAGE);
  renderEpisodes();
}
function renderEpisodes() {
  hideEpisodeTooltip();
  const line=lines[Number($('line').value)],entries=line?.episodes || [];
  const pageCount=Math.ceil(entries.length/EPISODES_PER_PAGE);
  episodePage=Math.max(0,Math.min(episodePage,pageCount-1));
  $('episodeCount').textContent=entries.length+' 集';
  $('startEpisode').querySelector('span').textContent='播放 '+(entries[0]?.name || '正片');
  if(!episode && !playbackRecord)$('startEpisode').hidden=!entries.length;
  const pages=$('episodePages');pages.hidden=pageCount<=1;
  pages.replaceChildren(...Array.from({length:pageCount},(_,index)=>{
    const start=index*EPISODES_PER_PAGE+1,end=Math.min((index+1)*EPISODES_PER_PAGE,entries.length);
    const button=el('button',start+'-'+end+'集');button.type='button';
    button.classList.toggle('active',index===episodePage);
    button.setAttribute('aria-current',index===episodePage?'page':'false');
    button.setAttribute('aria-controls','episodes');
    button.onclick=()=>{episodePage=index;renderEpisodes();};
    return button;
  }));
  const start=episodePage*EPISODES_PER_PAGE;
  $('episodes').replaceChildren(...entries.slice(start,start+EPISODES_PER_PAGE).map(e=>{
    const b=el('button',e.name);b.type='button';
    b.classList.toggle('active',e===episode);
    b.setAttribute('aria-describedby','episodeTooltip');
    b.onmouseenter=()=>showEpisodeTooltip(b,e.name);b.onmouseleave=hideEpisodeTooltip;
    b.onfocus=()=>showEpisodeTooltip(b,e.name);b.onblur=hideEpisodeTooltip;
    b.onclick=async()=>{selectEpisode(line,e);await resolveEpisode(line,e);};return b;
  }));
}
let cancelMediaInit=null,routeAttempt=null;
function clearRouteTimer(state=routeAttempt){if(state){clearTimeout(state.timer);state.timer=null;}}
function cancelRouteRetry(){
  clearMissingParts();
  const previous=routeAttempt;routeAttempt=null;
  if(previous){clearRouteTimer(previous);previous.controller?.abort();}
}
function currentRoute(state,selection=state?.selection){
  return state && routeAttempt===state && selection===episodeRequest && state.selection===selection &&
    state.detail===detailRequest && state.context===request && !$('playerSection').hidden;
}
function episodeNumber(name){
  const text=String(name || '').normalize('NFKC').trim();
  const match=/^(?:第\s*0*(\d+)\s*[集话期回]|(?:EP?\s*)?0*(\d+)(?:\s*[集话期回])?\s*$)/i.exec(text);
  if(match)return Number(match[1] || match[2]);
  const chinese=/^第\s*([零〇一二两三四五六七八九十百千]+)\s*[集话期回]/.exec(text);
  if(!chinese)return null;
  const digits={零:0,〇:0,一:1,二:2,两:2,三:3,四:4,五:5,六:6,七:7,八:8,九:9},units={十:10,百:100,千:1000};
  let total=0,digit=0;
  for(const char of chinese[1]){if(char in units){total+=(digit || 1)*units[char];digit=0;}else digit=digits[char];}
  return total+digit;
}
const episodeExtra=/预告|花絮|解说|片段|试看|彩蛋|trailer|preview/i;
const normalizeEpisode=name=>String(name || '').normalize('NFKC').toLowerCase().replace(/\s+/g,'');
const episodeLanguage=name=>normalizeEpisode(name).replace(/普通话/g,'国语').match(/国语|粤语|英语|日语|韩语|原声|原音/g)?.join() || '';
function compatibleEpisodes(origin,target,line){
  const wanted=episodeLanguage(target.name) || episodeLanguage(origin.flag);
  const extra=episodeExtra.test(target.name),language=episodeLanguage(line.flag);
  return line.episodes.filter(e=>episodeExtra.test(e.name)===extra && (episodeLanguage(e.name) || language)===wanted);
}
function nextEpisode(line,entry){
  if(line.episodes.length<2 || episodeExtra.test(entry.name))return null;
  const entries=compatibleEpisodes(line,entry,line);
  const index=entries.indexOf(entry);
  if(index<0)return null;
  // Keep the source order for named chapters unless numbering shows newest first.
  const first=episodeNumber(entries[0].name),last=episodeNumber(entries[entries.length-1].name);
  const descending=first!==null && last!==null && first>last;
  return entries[index+(descending?-1:1)];
}
function matchingEpisode(state,line){
  const candidates=compatibleEpisodes(state.origin,state.target,line);
  const name=normalizeEpisode(state.target.name),exact=candidates.filter(e=>normalizeEpisode(e.name)===name);
  if(name && exact.length===1)return exact[0];
  const number=episodeNumber(state.target.name);
  if(number!==null){const numbered=candidates.filter(e=>episodeNumber(e.name)===number);return numbered.length===1?numbered[0]:null;}
  return state.origin.episodes.length===1 && line.episodes.length===1 && candidates.length===1 && episodeNumber(line.episodes[0].name)===null &&
    !episodeExtra.test(state.target.name) && !episodeExtra.test(line.episodes[0].name)?line.episodes[0]:null;
}
function armRouteStartup(epoch){
  const state=routeAttempt;
  const timeout=desktopPlayback?.codec || $('mode').value==='compatible'?90000:
    desktopPlayback && !desktopPlayback.failures.length?15000:45000;
  if(!currentRoute(state)){
    if(desktopPlayback){
      clearTimeout(directStartupTimer);
      directStartupTimer=setTimeout(()=>playbackFailed(epoch,'视频加载超时，未能开始播放'),timeout);
    }
    return;
  }
  if(state.finished)return;
  clearRouteTimer(state);state.epoch=epoch;state.stage='loading';
  state.timer=setTimeout(()=>{
    if(currentRoute(state) && state.epoch===epoch && epoch===playingEpoch)
      playbackFailed(epoch,'视频加载超时，未能开始播放');
  },timeout);
}
function clearPlaybackStartup(epoch){
  if(epoch!==playingEpoch)return;
  clearTimeout(directStartupTimer);directStartupTimer=null;
  if(currentRoute(routeAttempt) && routeAttempt.epoch===epoch){
    clearRouteTimer();routeAttempt.stage='playing';
  }
}
async function retryRoute(state,message,selection=state?.selection,missingPart=false){
  if(!currentRoute(state,selection) || state.switching || state.finished)return;
  state.switching=true;clearRouteTimer(state);state.controller?.abort();
  if(playbackRecord?.started && Number.isFinite(video.duration) && video.duration>0)
    state.resume=Math.max(0,video.previewTime ?? video.currentTime ?? 0);
  const index=lines.indexOf(state.line);let next=null,entry=null;
  for(let step=1;step<=lines.length;step++){
    const candidate=lines[(index+step)%lines.length];
    if(state.tried.has(candidate) || candidate.source!==state.origin.source)continue;
    const matched=matchingEpisode(state,candidate);
    if(matched){next=candidate;entry=matched;break;}
  }
  if(!next && missingPart && state.tried.size===1 && !state.refreshed){
    state.refreshed=true;
    return resolveEpisode(state.line,state.entry,null,state);
  }
  state.errors.push({flag:state.line.flag,message});
  if(!next){
    state.finished=true;
    await stop({preserveRoute:true});
    if(currentRoute(state,selection)){
      status(state.errors.length>1?'所有可用播放路线均失败（已尝试 '+state.errors.length+' 条）：'+message:message+'；没有其他可用的同集播放路线。');
      routeAttempt=null;
    }
    return;
  }
  state.switching=false;
  $('line').value=String(lines.indexOf(next));selectEpisode(next,entry);
  return resolveEpisode(next,entry,null,state);
}
function watchVOD(url){
  if(!nativeController || !desktopPlayback || !currentRoute(routeAttempt) || !url.startsWith('/media/'))return url;
  desktopPlayback.watch=(crypto.getRandomValues(new Uint32Array(1))[0]>>>1) || 1;
  return url+'?hlsWatch='+desktopPlayback.watch;
}
function clearMissingParts(){
  clearTimeout(routeAttempt?.missing?.timer);
  if(routeAttempt)routeAttempt.missing=null;
}
function observeVODPart(epoch,missing,confirmed=false){
  const state=routeAttempt;
  if(epoch!==playingEpoch || !currentRoute(state) || state.epoch!==epoch || state.finished || state.switching)return;
  if(!missing){clearMissingParts();return;}
  const failure=state.missing ??= {count:0,position:video.currentTime};
  failure.count++;
  if((failure.count<2 && !confirmed) || failure.timer)return;
  // A prefetch may fail minutes before playback reaches that part. Let
  // buffered playback continue, and respect a user pause or a hidden page.
  const check=()=>{
    if(!currentRoute(state) || epoch!==playingEpoch || state.missing!==failure)return;
    const paused=seekPreview.holding?!seekPreview.resumeWhenReady:video.paused;
    if(playbackRecord?.started && !video.ended && !(nativeController?.active && nativeController.ended) &&
        ((document.hidden && !inPiP()) || paused || Math.abs(video.currentTime-failure.position)>.1)){
      failure.position=video.currentTime;
      failure.timer=setTimeout(check,1500);
      return;
    }
    retryRoute(state,'当前线路的视频分片不存在（HTTP 404）',state.selection,true)
      .catch(error=>{if(currentRoute(state))status('自动切换路线失败：'+error.message);});
  };
  failure.timer=setTimeout(check,playbackRecord?.started?1500:300);
}
function codecLabel(codec){return codec==='hevc'?'H.265':'H.264';}
function browserSupportsHevc(){
  return [window.MediaSource,window.ManagedMediaSource].some(mse=>
    ['hvc1.1.6.L120.B0','hvc1.1.6.L153.B0','hvc1.1.6.L186.B0'].some(codec=>
      Boolean(mse?.isTypeSupported?.(`video/mp4; codecs="${codec}"`))));
}
function playbackFailed(epoch,message){
  if(epoch!==playingEpoch)return;
  if(currentRoute(routeAttempt) && routeAttempt.epoch===epoch && routeAttempt.missing?.timer)
    return retryRoute(routeAttempt,'当前线路的视频分片不存在（HTTP 404）',routeAttempt.selection,true);
  seekPreview.reset();
  setBuffering(false);
  if(playbackRecord?.kind==='local'){
    clearPlaybackStartup(epoch);
    status('本地文件播放失败，请检查文件是否完整或重新选择。');
    return;
  }
  const desktopFallback=Boolean(desktopPlayback);
  if(desktopFallback){
    if(desktopPlayback.selection!==episodeRequest)return;
    const started=playbackRecord?.started || (nativeController?.active && nativeController.started);
    const resume=(started || video.currentTime>0) && pendingResume===null && video.duration>0 && Number.isFinite(video.duration)
      ? video.currentTime || 0 : desktopPlayback.resumeAt;
    const selection=episodeRequest;
    const {engine,codec,failures}=desktopPlayback;
    const label=codec?`${codecLabel(codec)} 兼容播放失败`:'浏览器原画播放失败';
    const errors=[...failures,engine==='native'?message:`${label}：${message}`];
    // Retry the current route exactly once in each format. An unreadable source
    // still goes through the normal route fallback after the last attempt.
    // Only offer transcode fallbacks when FFmpeg is actually available.
    const canTranscode=!$('mode').options[1]?.disabled;
    const next=!codec && !failures.length?(engine==='native'?'browser':'native'):
      !codec?(canTranscode?'h264':null):codec==='h264' && canTranscode && browserSupportsHevc()?'hevc':null;
    if(next)return startMode(playbackRecord,resume,{fallback:next,failures:errors}).catch(error=>{
      if(selection===episodeRequest && playingEpoch===epoch+1)status('重试播放失败：'+error.message);
    });
    message=errors.join('；');
  }
  const state=routeAttempt;
  if(currentRoute(state) && state.epoch===epoch && !state.finished){
    return retryRoute(state,message).catch(error=>{if(routeAttempt===state)status('自动切换路线失败：'+error.message);});
  }
  if(desktopFallback){
    const nextEpoch=playingEpoch+1;
    return stop().then(()=>{if(playingEpoch===nextEpoch)status(message);});
  }
  status(message);
}
async function resolveEpisode(line,e,saved=null,retry=null) {
  if(!retry)cancelRouteRetry();
  cancelPrefetch();
  if(!retry){browserDecodeTried=false;msePreference=0;}
  const state=retry || {origin:line,target:e,tried:new Set(),errors:[],resume:saved?historyPosition(saved):0,
    mode:$('mode').value,detail:detailRequest,context:request};
  routeAttempt=state;state.line=line;state.entry=e;state.selection=++episodeRequest;state.finished=false;state.switching=false;state.tried.add(line);
  state.pip=Boolean(nativeController?.pip || state.pip);
  const selection=state.selection;
  let phase='地址解析';
  try {
    await stop({preserveRoute:true,preserveFullscreen:true});
    if(!currentRoute(state,selection))return;
    setBuffering(true,'startup');
    state.epoch=playingEpoch;state.stage='resolving';state.controller=new AbortController();
    state.timer=setTimeout(()=>{if(currentRoute(state,selection))retryRoute(state,'地址解析超时',selection).catch(()=>{});},30000);
    status((state.tried.size>1?'正在自动切换至 ':state.refreshed?'正在重新获取播放地址 · ':'正在解析 ')+line.flag+' · '+e.name+'…');
    const result=await api('/api/query',{source:line.source,action:'play',params:{flag:line.flag,id:e.id}},state.controller.signal);
    if(!currentRoute(state,selection) || state.switching)return;
    clearRouteTimer(state);
    const record={...detailCard,flag:line.flag,episode_id:e.id,episode_key:String(line.episodes.indexOf(e)),episode_name:e.name,kind:'source'};
    if(result.embed){
      if(desktopPlaybackEnabled())throw Error('此解析接口只返回网页，内置播放器需要视频地址；请使用返回视频地址的解析接口。');
      await stop({preserveRoute:true});
      if(!currentRoute(state,selection))return;
      state.epoch=playingEpoch;state.stage='embed';
      original='';video.hidden=true;$('parserFrame').hidden=false;
      $('parserFrame').src=result.embed;$('mode').disabled=true;
      playbackRecord={...record,kind:'embed',started:true};saveHistory();
      status('网页解析 · '+(result.parser||'外部播放器')+' · 不使用本地转码');
    }else{
      if(!result.url)throw Error('站源未返回有效的视频地址');
      phase='播放加载';original=result.url;$('mode').value=state.mode;
      await startMode(record,state.resume);
    }
  }catch(err){if(currentRoute(state,selection))await retryRoute(state,phase+'失败：'+err.message,selection);}
}
async function stop({preserveRoute=false,preserveFullscreen=false,fast=false}={}) {
  clearMissingParts();
  $('resumeLine').hidden=true;
  if(!preserveRoute){cancelRouteRetry();episodeRequest++;}
  // Window closing already sent a keepalive history snapshot. Avoid joining a
  // possibly stalled foreground history request on that path.
  const saved=fast?Promise.resolve():saveHistory();playbackRecord=null;pendingResume=null;
  desktopPlayback=null;
  $('startEpisode').hidden=true;
  browserVideo.controls=false;
  browserVideo.removeAttribute('poster');
  renderDownload();
  clearTimeout(directStartupTimer);directStartupTimer=null;
  const epoch=++playingEpoch; $('resumePlayback').hidden=true;
  seekPreview.reset();audioSettings.reset();
  hideEpisodeTooltip();introSkipped=false;skipBoundsWarned=false;playbackLive=null;
  clearTimeout(jobHeartbeat);jobHeartbeat=null;
  clearTimeout(pictureTimer);pictureTimer=null;
  if(pictureFrame!==null)video.cancelVideoFrameCallback?.(pictureFrame);pictureFrame=null;pictureSeen=false;
  $('parserFrame').src='about:blank';$('parserFrame').hidden=true;video.hidden=false;applyPlaybackPolicy();
  if(hls){hls.destroy();hls=null;}
  if(cancelMediaInit){const cancel=cancelMediaInit;cancelMediaInit=null;cancel();}
  if(dash){dash.reset();dash=null;}
  const pipStopped=browserPiPActive()?exitBrowserPiP().catch(()=>{}):Promise.resolve();
  const nativeStopped=nativeController?.active?nativeController.stop():Promise.resolve();video=browserVideo;
  if(desktopControls.media===browserVideo)desktopControls.hide();
  const fullscreenStopped=preserveFullscreen?Promise.resolve():toggleBrowserFullscreen(false);
  browserVideo.pause();browserVideo.removeAttribute('src');browserVideo.load();setBuffering(false);
  const old=job;job='';
  renderPiP();
  const oldStopped=old?api('/api/stop',{job:old}).catch(()=>{}):Promise.resolve();
  // Keep the UI responsive while a window is being closed. The request still
  // runs in the background so native playback and compatibility transcodes can
  // still be cleaned up after the window has disappeared.
  if(fast)void Promise.allSettled([nativeStopped,fullscreenStopped,oldStopped]);
  await Promise.all([pipStopped,fast?Promise.resolve():nativeStopped,fast?Promise.resolve():fullscreenStopped,
    saved,fast?Promise.resolve():oldStopped]);
  return epoch;
}
async function sniffMedia(url,epoch) {
  for(let attempt=0;attempt<5;attempt++){
    if(epoch!==playingEpoch)return null;
    const controller=new AbortController(),timer=setTimeout(()=>controller.abort(),30000);
    try{
      const response=await fetch(url,{headers:{Range:'bytes=0-4095'},signal:controller.signal});
      if(!response.ok){
        const error=await response.json().catch(()=>({}));
        const code=error.upstream_status || response.status;
        if([404,425,429,500,502,503,504].includes(code)&&attempt<4){
          status('视频流准备中，正在重试 '+(attempt+1)+'/4…');
          await new Promise(resolve=>setTimeout(resolve,1000*(attempt+1)));continue;
        }
        throw Error(error.error || '媒体读取失败（HTTP '+code+'）');
      }
      const reader=response.body.getReader();let prefix=new Uint8Array(0);
      while(prefix.length<4096){const part=await reader.read();if(part.done)break;
        const chunk=part.value.subarray(0,4096-prefix.length),joined=new Uint8Array(prefix.length+chunk.length);joined.set(prefix);joined.set(chunk,prefix.length);prefix=joined;
        const text=new TextDecoder().decode(prefix);
        if(prefix.length>=16 && !/^\s*(?:<|\uFEFF)/.test(text))break;
      }
      sniffedContainer=/<(?:[\w.-]+:)?MPD(?:\s|>)/.test(new TextDecoder().decode(prefix))?'dash':prefix[0]===0x1a && prefix[1]===0x45 && prefix[2]===0xdf && prefix[3]===0xa3?'matroska':'';
      return new TextDecoder().decode(prefix).trimStart().startsWith('#EXTM3U');
    }finally{clearTimeout(timer);controller.abort();}
  }
}
async function startMode(record=playbackRecord,resumeAt=pendingResume ?? (video.currentTime || 0),{fallback=null,failures=[]}={}){
  if(record?.completed)resumeAt=0;
  if(currentRoute(routeAttempt))routeAttempt.resume=resumeAt;
  const selection=episodeRequest;
  // Internal retries must not kick the viewer out of fullscreen.
  const epoch=await stop({preserveRoute:true,preserveFullscreen:Boolean(routeAttempt) || desktopFullscreen});
  if(epoch!==playingEpoch || selection!==episodeRequest)return;
  if(desktopPlaybackEnabled()){
    const engine=!fallback || fallback==='native'?'native':'browser';
    const codec=['h264','hevc'].includes(fallback)?fallback:null;
    desktopPlayback={engine,codec,resumeAt,failures,selection};
  }
  armRouteStartup(epoch);
  try{
  playbackRecord=record?{...record,started:false,completed:false}:null;
  renderDownload();
  setBuffering(true,'startup');
  pendingResume=resumeAt>0?resumeAt:null;historyLastSaved=0;
  skipPrefs={...noSkip};
  loadSkipSettings(playbackRecord,epoch).then(()=>{
    if(epoch===playingEpoch && playbackRecord?.started)applySkips();
  });
  if(desktopPlayback?.engine==='native'){
    if(!await prepareNativePlayer())throw Error('内置播放器组件不可用，请重新安装好看视频。');
    if(epoch!==playingEpoch)return;
    status('内置播放器正在加载视频…');
    playbackLive=null;originalIsHls=false;
    const local=record?.kind==='local';
    if(!local)pendingResume=null;
    video=nativeController.media;
    nativeController.fullscreenActive=desktopFullscreen;
    nativeController.pip=Boolean(routeAttempt?.pip);
    if(routeAttempt)routeAttempt.pip=false;
    const loading=nativeController.load(watchVOD(original),local?0:resumeAt,epoch);
    syncDesktopFullscreen(desktopFullscreen);
    setBuffering(true,'startup');
    await loading;
    return;
  }
  const codec=desktopPlayback?.codec || ($('mode').value==='compatible'?'h264':null);
  if(codec){
    status(`正在启动 ${codecLabel(codec)} 转码，请稍候…`);
    const r=await api('/api/transcode',{media:original,seek:resumeAt,codec});
    if(epoch!==playingEpoch){await api('/api/stop',{job:r.job}).catch(()=>{});return;}
    job=r.job;keepJobAlive(job);
    playbackLive=!r.vod;
    let ready=false;
    for(let i=0;i<60;i++){
      if(epoch!==playingEpoch)return;
      const response=await fetch(r.url);if(response.ok){ready=true;break;}
      if(response.status===502)throw Error('FFmpeg 无法转换这条线路');
      await new Promise(resolve=>setTimeout(resolve,1000));
    }
    if(!ready)throw Error('转码准备超时，电脑可能无法实时处理该视频');
    status(r.vod?'正在加载整集视频，可拖动进度条跳转…':'正在加载兼容视频…');await attach(r.url,true,epoch);
  }else{
    status(fallback==='browser'?'正在用系统播放器重试…':'正在读取视频流…');
    sniffedContainer='';
    // The registry preserves known suffixes. A Range probe of an HLS URL
    // can otherwise trigger two manifest reads and a third one on attach.
    const isHls=original.endsWith('.m3u8')?true:original.endsWith('.mp4')?false:await sniffMedia(original,epoch);
    if(epoch!==playingEpoch || isHls===null)return;
    // Until metadata arrives, don't apply VOD-only skip rules to an HLS stream.
    originalIsHls=isHls;playbackLive=isHls;
    if(!desktopPlayback && !isHls && sniffedContainer==='matroska' && !$('mode').options[1]?.disabled){
      status('正在检查此线路的视频格式…');
      const info=await api('/api/media-codecs',{media:original});
      if(epoch!==playingEpoch)return;
      if(info.video.some(stream=>stream.codec_name==='hevc')){await recoverCodec(epoch,'matroskaHevc');return;}
    }
    status('正在加载视频…');
    await attach(original,isHls,epoch);
  }
  }catch(error){
    if(epoch!==playingEpoch)return;
    setBuffering(false);
    if(desktopPlayback)return playbackFailed(epoch,error.message);
    throw error;
  }
}
function tryVideoPlay(epoch){
  if(epoch!==playingEpoch)return;
  applySpeed();
  const result=video.play();
  watchPicture(epoch);
  result?.catch(error=>{
    if(epoch!==playingEpoch)return;
    if(error.name==='NotAllowedError'){
      clearTimeout(pictureTimer);pictureTimer=null;clearRouteTimer();
      clearTimeout(directStartupTimer);directStartupTimer=null;
      setBuffering(false);$('resumePlayback').hidden=false;status('浏览器阻止了自动播放，请点击画面中的播放按钮。');
    }else if(error.name!=='AbortError'){
      playbackFailed(epoch,'启动失败：'+error.name+' · '+error.message);
    }
  });
}
async function recoverCodec(epoch,details){
  if(epoch!==playingEpoch || codecFallbackEpoch===epoch)return;
  if(desktopPlayback){return playbackFailed(epoch,'无法解码此视频（'+details+'）');}
  if($('mode').value==='compatible' || !original || $('mode').options[1]?.disabled){
    if(originalIsHls && hlsEngine && !browserDecodeTried){
      browserDecodeTried=true;
      msePreference = hlsEngine==='native' ? 1 : 2;
      status('内置解码失败，正在切换浏览器解码重试…');
      const attempt=routeAttempt,selection=episodeRequest;
      try{await startMode();}catch(error){if(attempt===routeAttempt && selection===episodeRequest)playbackFailed(playingEpoch,'浏览器解码失败：'+error.message);}
      return;
    }
    playbackFailed(epoch,'浏览器不支持此视频编码（'+details+'），兼容转码也不可用');return;
  }
  codecFallbackEpoch=epoch;
  $('mode').value='compatible';
  status(['matroskaHevc','videoNoFrames'].includes(details)?'正在修复此线路的画面，切换兼容播放并保留源分辨率…':'浏览器不支持当前编码，正在自动切换 H.264 兼容播放，保留源分辨率…');
  const attempt=routeAttempt,selection=episodeRequest;
  try{await startMode();}catch(error){if(attempt===routeAttempt && selection===episodeRequest)playbackFailed(playingEpoch,'兼容播放失败：'+error.message);}
}
async function attach(url,isHls,epoch=playingEpoch){
  pictureSeen=false;
  if(desktopPlayback?.engine==='browser' && appPlatform==='darwin'){
    browserVideo.controls=false;
    desktopControls.show(browserVideo,{
      play:()=>tryVideoPlay(epoch),fullscreen:()=>toggleBrowserFullscreen(),expanded:desktopFullscreen,seekPreview
    });
    syncDesktopFullscreen(desktopFullscreen);
  }
  seekPreview.start();
  if(video.requestVideoFrameCallback)pictureFrame=video.requestVideoFrameCallback(()=>{
    if(epoch!==playingEpoch)return;
    pictureSeen=true;
    if(!seekPreview.pending){
      showBrowserControls();
      if(browserVideo.readyState>=2)setBuffering(false);
    }
    if(desktopPlayback?.engine==='browser')clearPlaybackStartup(epoch);
  });
  // WKWebView can report "playing" with only audio for HEVC in TS segments.
  // Remux these streams in hls.js and let the system decode the resulting fMP4.
  const macHls=isHls && appPlatform==='darwin' && desktopPlayback?.engine==='browser' &&
    !desktopPlayback.codec && browserSupportsHevc();
  const safariNative=!macHls && bufferMultiplier===1 && video.canPlayType('application/vnd.apple.mpegurl') && msePreference!==1 &&
    (appPlatform==='darwin' && desktopShell || /AppleWebKit/.test(navigator.userAgent) && !/Chrome|Chromium|Edg|Android/.test(navigator.userAgent));
  hlsEngine=!isHls?'':!safariNative && window.Hls?.isSupported() && msePreference!==2?'mse':'native';
  if(!isHls && sniffedContainer==='dash'){
    if(!window.dashjs)throw Error('DASH 播放组件未加载，请重新打开应用');
    const instance=window.dashjs.MediaPlayer().create();dash=instance;
    instance.updateSettings(dashBufferSettings(bufferMultiplier));
    await new Promise((resolve,reject)=>{
      let ready=false;
      const finish=()=>{clearTimeout(timer);if(cancelMediaInit===cancel)cancelMediaInit=null;ready=true;};
      const cancel=()=>{finish();resolve();};
      const timer=setTimeout(()=>{
        if(ready)return;
        if(epoch!==playingEpoch){cancel();return;}
        finish();instance.reset();reject(Error('DASH 视频加载超时，请重新选集'));
      },45000);
      cancelMediaInit=cancel;
      const events=window.dashjs.MediaPlayer.events;
      instance.on(events.STREAM_INITIALIZED,()=>{
        finish();
        if(epoch===playingEpoch){playbackLive=Boolean(instance.isDynamic?.());tryVideoPlay(epoch);}
        resolve();
      });
      instance.on(events.ERROR,event=>{
        if(epoch!==playingEpoch)return;
        const message=event.error?.message || '';
        if(/codec|sourcebuffer|append|mediasource/i.test(message)){finish();resolve();recoverCodec(epoch,'dashCodecError');return;}
        const initialized=ready;finish();const error=Error('DASH 视频读取失败（'+(event.error?.code || '未知')+'），请重新选集或切换线路。');
        if(!initialized)reject(error);else playbackFailed(epoch,error.message);
      });
      try{instance.initialize(video,url,false,pendingResume ?? undefined);}catch(error){finish();reject(error);}
    });
  }else if(hlsEngine==='mse'){
    const instance=new Hls({progressive:macHls,...hlsBufferSettings(bufferMultiplier),enableWorker:true,startPosition:pendingResume ?? -1,
      fragLoadingTimeOut:90000,
      fragLoadPolicy:{default:{maxTimeToFirstByteMs:60000,maxLoadTimeMs:90000,
        timeoutRetry:{maxNumRetry:2,retryDelayMs:1000,maxRetryDelayMs:4000},
        errorRetry:{maxNumRetry:3,retryDelayMs:1000,maxRetryDelayMs:4000,
          shouldRetry:(_,count,timeout,response,defaultRetry)=>
            response?.code===404 && playbackLive===false && !job && currentRoute(routeAttempt)?count<1:defaultRetry}}}});hls=instance;
    await new Promise((resolve,reject)=>{
      let ready=false;
      const finish=()=>{clearTimeout(timer);if(cancelMediaInit===cancel)cancelMediaInit=null;ready=true;};
      const cancel=()=>{finish();resolve();};
      const timer=setTimeout(()=>{finish();reject(Error('HLS 清单加载超时，请重新选集或切换线路'));},30000);
      cancelMediaInit=cancel;
      instance.on(Hls.Events.MEDIA_ATTACHED,()=>{if(epoch===playingEpoch)instance.loadSource(url);});
      instance.on(Hls.Events.LEVEL_LOADED,(_,data)=>{
        if(epoch!==playingEpoch)return;playbackLive=data.details.live;
      });
      instance.on(Hls.Events.MANIFEST_PARSED,()=>{
        finish();if(epoch===playingEpoch)tryVideoPlay(epoch);resolve();
      });
      // Rapid seeking aborts fragment requests; hls.js reports those as
      // fatal errors. Recover a few times before giving up on the route.
      let networkRecoveries=0, mediaRecoveries=0, retryNotice='';
      instance.on(Hls.Events.FRAG_LOADED,(_,data)=>{
        if(epoch!==playingEpoch || instance!==hls || data.frag?.type!=='main')return;
        observeVODPart(epoch,false);
        if(retryNotice && $('status').textContent===retryNotice)
          status(playbackRecord?.started?playbackLabel():'正在加载视频…');
        retryNotice='';
      });
      instance.on(Hls.Events.ERROR,(_,data)=>{
        if(epoch!==playingEpoch || instance!==hls)return;
        if(['bufferAddCodecError','bufferIncompatibleCodecsError','manifestIncompatibleCodecsError'].includes(data.details)){
          if(!ready)cancel();
          recoverCodec(epoch,data.details);return;
        }
        if(data.details==='fragLoadError' && data.frag?.type==='main' && data.response?.code===404 &&
            playbackLive===false && !job && currentRoute(routeAttempt)){
          observeVODPart(epoch,true,data.fatal);
          if(!playbackRecord?.started || video.readyState<3)status(retryNotice='视频分片暂时不可用（HTTP 404），正在重试…');
          return;
        }
        if(!data.fatal){
          if(data.type==='networkError')status(retryNotice='视频分片正在重试：'+data.details+(data.response?.code?' · HTTP '+data.response.code:''));
          return;
        }
        if(data.type===Hls.ErrorTypes.NETWORK_ERROR && networkRecoveries<3){
          networkRecoveries++;
          status('视频加载中断，正在重新加载（'+networkRecoveries+'/3）…');
          try{instance.startLoad();return;}catch{/* fall through to failure */}
        }
        if(data.type===Hls.ErrorTypes.MEDIA_ERROR && mediaRecoveries<2){
          mediaRecoveries++;
          status('正在恢复播放…');
          try{instance.recoverMediaError();return;}catch{/* fall through to failure */}
        }
        const initialized=ready;finish();
        const error=Error('HLS 播放失败：'+data.details);
        if(!initialized)reject(error);else playbackFailed(epoch,error.message);
      });
      instance.attachMedia(video);
    });
  }else{
    if(isHls&&!video.canPlayType('application/vnd.apple.mpegurl'))throw Error('此浏览器无法加载 HLS，请检查播放组件或换用支持的浏览器');
    await new Promise((resolve,reject)=>{
      const media=video;
      const cleanup=()=>{clearTimeout(timer);if(cancelMediaInit===cancel)cancelMediaInit=null;media.removeEventListener('loadedmetadata',loaded);media.removeEventListener('error',failed);};
      const cancel=()=>{cleanup();resolve();};
      const loaded=()=>{
        cleanup();
        if(epoch===playingEpoch){
          if(isHls && !job)playbackLive=!Number.isFinite(media.duration);
          tryVideoPlay(epoch);
        }
        resolve();
      };
      const failed=()=>{cleanup();reject(Error('浏览器无法读取媒体，错误码 '+(media.error?.code || '未知')));};
      const timer=setTimeout(()=>{cleanup();reject(Error('媒体加载超时，请重新选集或切换兼容模式'));},30000);
      cancelMediaInit=cancel;
      video.addEventListener('loadedmetadata',loaded);video.addEventListener('error',failed);
      video.preload=bufferMultiplier>1?'auto':'metadata';
      video.src=isHls?watchVOD(url):bufferMultiplier>1 && url.startsWith('/media/') ? url+'?readAhead='+bufferMultiplier : url;
      video.load();
    });
  }
}
$('resumePlayback').onclick=()=>{armRouteStartup(playingEpoch);tryVideoPlay(playingEpoch);};
function watchPicture(epoch){
  clearTimeout(pictureTimer);if(nativeController?.active || $('mode').value==='compatible' || !original)return;
  const start=video.currentTime || 0;
  pictureTimer=setTimeout(async()=>{
    if(epoch!==playingEpoch || video.paused || video.seeking || pictureSeen)return;
    const frames=video.getVideoPlaybackQuality?.().totalVideoFrames ?? video.webkitDecodedFrameCount;
    if(video.videoWidth>0 && (frames===undefined || frames>0)){
      if(desktopPlayback)clearPlaybackStartup(epoch);
      return;
    }
    try{
      if(desktopPlayback?.codec){
        if(video.currentTime>=start+2)await recoverCodec(epoch,'videoNoFrames');
        return;
      }
      const info=await api('/api/media-codecs',{media:original});
      if(epoch!==playingEpoch || video.paused || video.seeking || pictureSeen)return;
      if(!info.video.length){
        if(desktopPlayback && playbackRecord?.started)clearPlaybackStartup(epoch);
        return;
      }
      // Some Windows decoders accept metadata but never produce the first frame
      // or fire `playing`. Check codec support before treating a stalled clock
      // as a slow network; do not transcode an ordinary unbuffered network wait.
      const hevc=info.video.some(stream=>stream.codec_name==='hevc');
      const unsupported=hevc && typeof video.canPlayType==='function' &&
        !['hvc1.1.6.L153.B0','hvc1.2.4.L153.B0','hev1.2.4.L153.B0'].some(codec=>video.canPlayType('video/mp4; codecs="'+codec+'"'));
      const buffered=Array.from({length:video.buffered?.length || 0},(_,i)=>[video.buffered.start(i),video.buffered.end(i)])
        .some(([begin,end])=>begin<=video.currentTime+.1 && end>video.currentTime+.5);
      if(unsupported || buffered || video.currentTime>=start+2)await recoverCodec(epoch,'videoNoFrames');
    }catch(error){
      if(epoch!==playingEpoch)return;
      if(desktopPlayback)return playbackFailed(epoch,'暂无画面：'+error.message);
      status('暂无画面，请尝试兼容播放：'+error.message);
    }
  },5000);
}
video.addEventListener('playing',()=>{
  if(nativeController?.active && playbackSpeed!==1)applySpeed();
  if(desktopPlayback?.engine!=='browser' || pictureSeen)clearPlaybackStartup(playingEpoch);
  resumeProgress();
  if(playbackRecord){
    const first=!playbackRecord.started;
    playbackRecord.started=true;playbackRecord.completed=false;saveHistory();
    if(first && playbackRecord.kind==='source' && routeAttempt?.line!==lines[Number($('line').value)])updateLineResume();
  }
  watchPicture(playingEpoch);$('resumePlayback').hidden=true;
  status((currentRoute(routeAttempt) && routeAttempt.tried.size>1?'已自动切换至 '+routeAttempt.line.flag+' · ':'')+playbackLabel());
  applySkips();
  renderDownload();
});
video.addEventListener('timeupdate',()=>{if(Date.now()-historyLastSaved>=10000)saveHistory();});
video.addEventListener('timeupdate',()=>applySkips());
video.addEventListener('ended',()=>{
  if(nativeController?.active?nativeController.ended:browserVideo.ended)finishEpisode();
});
for(const event of ['pause','seeked','ended'])video.addEventListener(event,()=>saveHistory());
for(const event of ['loadedmetadata','durationchange'])video.addEventListener(event,()=>{resumeProgress();applySkips();});
document.addEventListener?.('visibilitychange',()=>{if(document.visibilityState==='hidden')saveHistory(true);});
let nativeSeekTimer;
function setBuffering(active,reason='buffer'){
  clearTimeout(nativeSeekTimer);
  const native=Boolean(nativeController?.active);
  const seekOverlay=active && reason==='seek';
  const wasSeeking=videoViewport.dataset.loading==='seek';
  if(active){
    videoViewport.dataset.loading=reason;
    $('bufferingText').textContent=reason==='seek'?'跳转加载中…':'缓冲中…';
    if(reason==='startup')browserVideo.controls=false;
  }else delete videoViewport.dataset.loading;
  $('buffering').hidden=!active || native;
  // The OS video surface stays visible. macOS draws a spinner above it,
  // and Windows uses the control bar below its child window.
  if(native && wasSeeking!==seekOverlay)nativeController.syncBounds();
  const badge=$('nativeBuffering');
  badge.textContent=seekOverlay?'跳转加载中…':'缓冲中…';
  badge.hidden=!active || !native || (seekOverlay && appPlatform==='darwin');
}
browserVideo.addEventListener('waiting',()=>{
  if($('playerSection').hidden || (!playbackRecord && !routeAttempt) || seekPreview.pending)return;
  if(!nativeController?.active && videoViewport.dataset.loading==='startup')return;
  if(video.seeking && nativeController?.active)return;
  status('正在缓冲视频…');
  setBuffering(true);
});
browserVideo.addEventListener('seeking',()=>{
  if(!nativeController?.active)return;
  clearTimeout(nativeSeekTimer);
  nativeSeekTimer=setTimeout(()=>{
    if(nativeController?.active && video.seeking)setBuffering(true,'seek');
  },220);
});
for(const event of ['playing','timeupdate','seeked','pause','ended','error']){
  browserVideo.addEventListener(event,()=>{
    if(nativeController?.active){
      if(event==='ended' || event==='error' || (!video.seeking && !nativeController.state.buffering))setBuffering(false);
    }else if(event==='ended'){
      seekPreview.endPlayback();
      setBuffering(false);
    }else if(event==='error' && browserVideo.error){
      seekPreview.reset();
      setBuffering(false);
    }else if(!seekPreview.pending && !browserVideo.seeking &&
      (browserVideo.readyState>=2 || (event==='pause' && videoViewport.dataset.loading!=='startup'))){
      if(browserVideo.readyState>=2)showBrowserControls();
      setBuffering(false);
    }
  });
}

// Jobs belong to their original media route, independent of the active episode.
let downloads=[], downloadTimer, downloadSeq=0;
const startingDownloads=new Set();
function downloadProgress(item){
  if(item.total>0)return Math.min(99,Math.floor(item.done/item.total*100))+'%';
  return (item.done/1048576).toFixed(1)+' MB';
}
function runningDownloadText(item){
  if(item.pausing)return '正在保存进度…';
  if(item.verify_total>0)return '正在校验 '+Math.floor(item.verified/item.verify_total*100)+'%';
  return (item.retrying?'正在重连 ':'正在下载 ')+downloadProgress(item);
}
function transferSize(bytes){
  const unit=bytes>=1073741824?3:bytes>=1048576?2:bytes>=1024?1:0;
  return (bytes/1024**unit).toFixed(unit===3?2:unit?1:0)+' '+['B','KB','MB','GB'][unit];
}
// Estimate from completed bytes or segments, never from the size of a
// preallocated file. Drop stale samples after sleep, verification or a retry.
function sampleDownloads(items,now=performance.now()){
  const previous=new Map(downloads.map(item=>[item.id,item]));
  for(const item of items){
    if(item.state!=='running' || item.pausing || item.retrying || item.verify_total>0)continue;
    const old=previous.get(item.id);
    const samples=item.samples=old?.segments===item.segments && item.done>=old.done?
      (old.samples || []).filter(s=>now-s.at<10000):[];
    if(!samples.length || now-samples.at(-1).at>=500)samples.push({at:now,done:item.done});
    const first=samples[0],elapsed=(now-first.at)/1000;
    if(elapsed<.8 || item.done===first.done)continue;
    const rate=(item.done-first.done)/elapsed;
    item.speed=item.segments?rate.toFixed(1)+' 分片/秒':transferSize(rate)+'/秒';
    if(elapsed>=3 && item.total>item.done){
      const seconds=Math.ceil((item.total-item.done)/rate);
      item.speed+=' · 预计剩余 '+clockTime(seconds);
    }
  }
}
function renderDownload(){
  const button=$('downloadVideo'),info=$('downloadInfo');
  button.hidden=mobileViewer || !playbackRecord || playbackRecord.kind==='local' || !original;
  info.hidden=true;
  const running=downloads.filter(item=>item.state==='running').length;
  $('downloadBadge').hidden=!running;
  $('downloadBadge').textContent=running;
  if(button.hidden)return;
  const item=downloads.find(task=>task.media===original);
  button.disabled=startingDownloads.has(original);
  const label=button.querySelector('span');
  label.textContent=button.disabled?'正在创建…':'下载本集';
  if(!item || button.disabled)return;
  if(item.state==='running')label.textContent=runningDownloadText(item);
  if(item.state==='done')label.textContent='已下载';
  if(item.state==='paused' || item.state==='error' || item.state==='canceled')label.textContent=item.resumable?'继续下载':'重新下载';
  if(item.state==='error' || item.state==='done' || item.state==='paused'){
    info.textContent=item.state==='done'?'已保存至 '+item.path:(item.message || '已暂停')+(item.resumable && item.done?' · 已保留 '+downloadProgress(item):'');
    info.classList.toggle('error',item.state==='error');
    info.hidden=false;
  }
}
function renderJobs(){
  if(!$('downloadsDialog').open)return;
  const list=$('downloadList');
  if(!downloads.length){
    list.replaceChildren(el('p','暂无下载任务。播放视频后，点击「下载本集」即可保存。','history-empty'));
    return;
  }
  // Keep cancel buttons mounted while polling so focus and clicks survive updates.
  if(list.firstElementChild?.tagName==='P')list.replaceChildren();
  const existing=new Map([...list.children].map(row=>[row.dataset.id,row]));
  downloads.forEach((item,i)=>{
    let row=existing.get(item.id);
    existing.delete(item.id);
    if(!row){
      row=el('article');
      row.dataset.id=item.id;
      const detail=el('div'),progress=el('progress');
      progress.setAttribute('aria-label',item.title+' 下载进度');
      detail.append(el('strong',item.title),el('small'),progress);
      const actions=el('div',undefined,'download-actions');
      actions.append(el('button'),el('button','放弃'),el('button','删除记录'));
      row.append(detail,actions);
    }
    if(list.children[i]!==row)list.insertBefore(row,list.children[i]||null);
    const progress=row.querySelector('progress'),[action,discard,remove]=row.querySelectorAll('button');
    const running=item.state==='running',done=item.state==='done';
    progress.hidden=!running && !item.resumable;
    const verifying=running && item.verify_total>0;
    progress.setAttribute('aria-label',item.title+(verifying?' 校验进度':' 下载进度'));
    if(verifying){progress.max=item.verify_total;progress.value=item.verified;}
    else if(item.total>0){progress.max=item.total;progress.value=item.done;}
    else progress.removeAttribute('value');
    const units=item.segments?' · '+item.done+' / '+item.total+' 个分片':
      item.total>0?' · '+transferSize(item.done)+' / '+transferSize(item.total):'';
    const saved=item.resumable && item.done?' · 已保留 '+downloadProgress(item)+units:'';
    row.querySelector('small').textContent=running?runningDownloadText(item)+units+(verifying?' · 已下载 '+downloadProgress(item):'')+(item.speed?' · '+item.speed:''):
      done?'已保存 · '+item.path:item.state==='paused'?(item.message || '已暂停')+saved:
      item.state==='error'?item.message+saved:'已取消';
    row.classList.toggle('error',item.state==='error');
    action.textContent=running?'暂停':done?'打开目录':item.resumable?'继续下载':'重试';
    action.disabled=item.pausing || startingDownloads.has(item.id) || startingDownloads.has(item.media);
    action.onclick=async()=>{
      if(done)return $('openFolder').click();
      if(!running)return startDownload(item.media,item.title,{id:item.id});
      await updateDownload(item.id,'pause');
    };
    discard.hidden=!running && !item.resumable;
    discard.textContent=running?'取消下载':'放弃';
    remove.hidden=running;
    discard.disabled=remove.disabled=action.disabled;
    discard.onclick=()=>confirmDownloadRemoval(item,'cancel');
    remove.onclick=()=>confirmDownloadRemoval(item,'delete');
  });
  for(const row of existing.values())row.remove();
}
function confirmDownloadRemoval(item,action){
  const dialog=$('discardDownloadDialog'), discard=action==='cancel';
  const running=item.state==='running';
  $('discardDownloadTitle').textContent=running?'取消下载？':discard?'放弃下载？':'删除下载记录？';
  const message=discard?'将同时删除已下载的部分。':
    item.resumable?'已下载的部分会保留在磁盘上，删除记录后无法继续此任务。':
    item.state==='done'?'已保存的视频会保留在磁盘上。':'';
  $('discardDownloadText').textContent=running?'将删除「'+item.title+'」已下载的部分。如需保留进度，请选择暂停。':'将删除「'+item.title+'」的下载记录。'+message;
  const confirmButton=$('confirmDiscardDownload');
  confirmButton.textContent=running?'确认取消下载':discard?'确认放弃':'确认删除';
  confirmButton.onclick=()=>{
    dialog.close();
    const current=downloads.find(task=>task.id===item.id);
    if(current && current.state===item.state)updateDownload(item.id,action);
  };
  dialog.showModal();
}
async function updateDownload(id,action){
  if(startingDownloads.has(id))return;
  $('downloadNotice').textContent='';
  startingDownloads.add(id);
  renderJobs();
  try{
    await api('/api/download/'+action,{id});
    await refreshDownloads();
  }catch(error){$('downloadNotice').textContent=error.message;}
  finally{startingDownloads.delete(id);renderJobs();}
}
$('keepDownload').onclick=()=>$('discardDownloadDialog').close();
async function refreshDownloads(){
  clearTimeout(downloadTimer);
  const seq=++downloadSeq;
  try{
    const result=await api('/api/download');
    if(seq!==downloadSeq)return;
    sampleDownloads(result.items);
    downloads=result.items;
    $('downloadPath').textContent=result.directory;
    renderDownload();renderJobs();
  }catch(e){
    if(seq!==downloadSeq)return;
    $('downloadNotice').textContent=e.message;
  }
  if(downloads.some(task=>task.state==='running'))downloadTimer=setTimeout(refreshDownloads,1000);
  else if($('downloadsDialog').open && downloads.length)downloadTimer=setTimeout(refreshDownloads,2500);
}
async function startDownload(media,title,{id,record}={}){
  const key=id || media;
  if(startingDownloads.has(key))return;
  $('downloadNotice').textContent='';
  startingDownloads.add(key);renderDownload();renderJobs();
  try{
    const episode=record?.kind==='source'?{source:record.source,line:record.flag,episode:record.episode_id}:{};
    const task=id?await api('/api/download/resume',{id}):await api('/api/download',{media,title,...episode});
    downloads=[task,...downloads.filter(item=>item.id!==task.id)];
    refreshDownloads();
  }catch(e){
    $('downloadNotice').textContent=e.message;
    if(media===original)status('无法下载 · '+e.message);
  }finally{
    startingDownloads.delete(key);renderDownload();renderJobs();
  }
}
$('downloadVideo').onclick=()=>{
  const task=downloads.find(item=>item.media===original);
  if(task && ['running','done'].includes(task.state))return $('downloadsOpen').click();
  if(!playbackRecord || !original)return;
  if(task?.resumable)return startDownload(original,task.title,{id:task.id});
  startDownload(original,[playbackRecord.title,playbackRecord.episode_name].filter(Boolean).join(' '),{record:playbackRecord});
};
$('playerDownloads').onclick=$('downloadsOpen').onclick=()=>{
  $('downloadNotice').textContent='';
  $('downloadsDialog').showModal();
  renderJobs();
  refreshDownloads();
};
window.addEventListener('focus',()=>{
  if(!mobileViewer && downloads.length)refreshDownloads();
});
$('closeDownloads').onclick=()=>$('downloadsDialog').close();
$('openFolder').onclick=async()=>{
  try{await api('/api/download/folder',{});}catch(e){$('downloadNotice').textContent=e.message;}
};

// Source management: simple fields for daily use, full JSON for bulk import.
function configStatus(message, error=false) { $('configStatus').textContent=message; $('configStatus').classList.toggle('error',error); }
function showSourceTab(pane){
  document.querySelectorAll('.source-tabs button').forEach(b=>b.setAttribute('aria-pressed',String(b.dataset.pane===pane)));
  document.querySelector('.source-manager').hidden=pane!=='sources';
  document.querySelector('.subscription-panel').hidden=pane!=='subscribe';
  document.querySelector('.parser-manager').hidden=pane!=='parsers';
  document.querySelector('.config-toolbar').hidden=$('advancedConfig').hidden=pane!=='import';
  $('remoteImportPanel').hidden=true;
  $('configDialog').scrollTop=0;
}
document.querySelectorAll('.source-tabs button').forEach(b=>b.onclick=()=>showSourceTab(b.dataset.pane));
function openSources() {
  if(mobileViewer){note('请在电脑端添加或管理站源。');return;}
  $('configText').value=JSON.stringify(cfg,null,2); configStatus(''); renderParsers();
  renderSubscription();
  showSourceTab('sources');
  $('configDialog').showModal();
  const selected=cfg.sources.find(s=>s.key===source) || cfg.sources[0];
  if(selected)editSource(selected.key);else newSource();
  if(!selected)$('closeSettings').focus();
  $('configDialog').scrollTop=0;
}
function updateSubscriptionControls(busy=false){
  const picker=$('subscriptionPicker');
  const hasActive=Boolean(subscription.url);
  picker.disabled=busy || !hasActive;
  $('switchSubscription').disabled=busy || !picker.value || picker.value===subscription.url;
  $('subscriptionUrl').disabled=$('addSubscription').disabled=busy;
  for(const id of ['subscriptionLine','subscriptionEnabled','refreshSubscription','saveSubscription']){
    $(id).disabled=busy || !hasActive;
  }
}
function subscriptionStatus(message,error=false){
  $('subscriptionStatus').textContent=message;
  $('subscriptionStatus').classList.toggle('error',error);
}
function renderSubscription(){
  const picker=$('subscriptionPicker');
  const saved=subscription.subscriptions || (subscription.url?[subscription.url]:[]);
  const options=saved.map(url=>{
    const option=el('option',(url===subscription.url?'使用中 · ':'')+url);
    option.value=url;
    return option;
  });
  if(!options.length){const option=el('option','暂无订阅');option.value='';options.push(option);}
  picker.replaceChildren(...options);
  picker.value=subscription.url || '';
  const automatic=el('option','自动选择第一条线路');automatic.value='';
  $('subscriptionLine').replaceChildren(automatic,...(subscription.lines || []).map(line=>{
    const option=el('option',line.name);option.value=line.url;return option;
  }));
  $('subscriptionLine').value=subscription.line || '';
  $('subscriptionLineField').hidden=!(subscription.lines?.length);
  $('subscriptionEnabled').checked=Boolean(subscription.enabled);
  updateSubscriptionControls(configWriteBusy);
  subscriptionStatus(subscription.error || (subscription.last_success?
    '最近同步 · '+new Date(subscription.last_success*1000).toLocaleString():
    subscription.url?'尚未同步，可点击「立即更新」':'添加一个订阅地址以加载站源。'),Boolean(subscription.error));
}
async function syncSubscription(action){
  if(configWriteBusy){subscriptionStatus('配置正在保存，请稍后重试。',true);return;}
  const previous=subscription.url;
  const chosen=$('subscriptionPicker').value;
  const line=$('subscriptionLine').value;
  const body={action};
  if(action==='add')body.url=$('subscriptionUrl').value.trim();
  if(action==='switch')body.url=chosen;
  if(action==='save')Object.assign(body,{url:previous, enabled:$('subscriptionEnabled').checked,line});
  const syncsConfig=action==='switch' || action==='refresh' || (action==='add' && !previous) ||
    (action==='save' && line!==(subscription.line || ''));
  configWriteBusy=true;
  updateSubscriptionControls(true);
  subscriptionStatus(({add:'正在添加订阅…',switch:'正在切换订阅…',save:'正在保存设置…',refresh:'正在更新订阅…'})[action]);
  try{
    const result=await api(action==='refresh'?'/api/config/refresh':'/api/config/subscription',body);
    subscription=result.subscription;
    renderSubscription();
    if(action==='add')$('subscriptionUrl').value='';
    if(syncsConfig){
      cfg=result.config;cfg.parsers ||= [];
      $('configText').value=JSON.stringify(cfg,null,2);renderParsers();
      fillSources(previous===subscription.url?source:'');
      const selected=cfg.sources.find(s=>s.key===source) || cfg.sources[0];
      if(selected)editSource(selected.key);else newSource();
      const outcome=action==='switch'?'已切换':action==='add'?'已添加并启用':'已同步';
      subscriptionStatus(outcome+' · '+cfg.sources.length+' 个站源、'+cfg.parsers.length+' 个解析接口'+
        ((result.warnings || []).length?'。'+result.warnings.join(' '):''));
    }else if(action==='add'){
      $('subscriptionPicker').value=body.url;
      subscriptionStatus('已添加，可点击「切换订阅」加载。');
    }else{
      subscriptionStatus('设置已保存。');
    }
  }catch(error){subscriptionStatus('操作失败，继续使用当前配置。'+error.message,true);}
  finally{configWriteBusy=false;updateSubscriptionControls();}
}
$('subscriptionPicker').onchange=()=>updateSubscriptionControls(configWriteBusy);
$('addSubscriptionForm').onsubmit=event=>{event.preventDefault();return syncSubscription('add');};
$('switchSubscription').onclick=()=>syncSubscription('switch');
$('saveSubscription').onclick=()=>syncSubscription('save');
$('refreshSubscription').onclick=()=>syncSubscription('refresh');
function renderManagedSources() {
  $('sourceTotal').textContent='已添加 '+cfg.sources.length+' 个源';
  $('managedSources').replaceChildren(...cfg.sources.map((s,index)=>{
    const row=el('div',undefined,'managed-source-row');row.draggable=!sourceOrderBusy;row.setAttribute('data-source-key',s.key);
    const handle=el('span','⠿','source-drag-handle');handle.setAttribute('aria-hidden','true');handle.title='拖动调整顺序';row.append(handle);
    const b=el('button',undefined,'managed-source');b.type='button';b.classList.toggle('selected',s.key===editingKey&&!editorNew);
    b.append(el('span',s.type==='python'?'PY':s.type==='js'?'JS':s.type==='jar'?'JAR':s.type==='unsupported'?'—':'API','source-icon'));
    const info=el('span',undefined,'source-item-info');info.append(el('strong',s.name || s.key),el('small',s.type==='python'?'Python 站源':s.type==='js'?'JavaScript 站源':s.type==='jar'?'TVBox JAR · 需要桥接':s.type==='unsupported'?'TVBox 暂不支持的源':s.api_format==='xml'?'XML API 服务':'JSON API 服务'));b.append(info);
    if(sourceUnavailable(s))b.append(el('span',s.type==='jar'?'待桥接':'暂不支持','disabled-source-label'));
    else if(!isSourceEnabled(s))b.append(el('span','已禁用','disabled-source-label'));
    else if(s.key===source)b.append(el('span','使用中','current-source-label'));
    b.onclick=()=>{configStatus('');editSource(s.key);};row.append(b);
    const controls=el('span',undefined,'source-order-controls');
    for(const [label,offset] of [['上移',-1],['下移',1]]){
      const move=el('button',offset<0?'↑':'↓');move.type='button';move.title=label;move.setAttribute('aria-label',label+' '+(s.name || s.key));
      move.disabled=sourceOrderBusy || !cfg.sources[index+offset];
      move.onclick=()=>moveSource(s.key,cfg.sources[index+offset]?.key,offset>0);controls.append(move);
    }
    row.append(controls);
    row.ondragstart=event=>{if(sourceOrderBusy){event.preventDefault();return;}draggedSourceKey=s.key;event.dataTransfer.effectAllowed='move';event.dataTransfer.setData('text/plain',s.key);row.classList.add('dragging');};
    row.ondragend=()=>{draggedSourceKey='';row.classList.remove('dragging');for(const child of $('managedSources').children)child.classList.remove('drop-target');};
    row.ondragover=event=>{if(draggedSourceKey&&draggedSourceKey!==s.key&&!sourceOrderBusy){event.preventDefault();event.dataTransfer.dropEffect='move';row.classList.add('drop-target');}};
    row.ondragleave=()=>row.classList.remove('drop-target');
    row.ondrop=event=>{event.preventDefault();row.classList.remove('drop-target');const key=draggedSourceKey;draggedSourceKey='';if(key&&key!==s.key){const bounds=row.getBoundingClientRect();moveSource(key,s.key,event.clientY>bounds.top+bounds.height/2);}};
    return row;
  }));
}
async function moveSource(key,targetKey,after=false){
  if(configWriteBusy || !targetKey || key===targetKey)return;
  const sources=[...cfg.sources],from=sources.findIndex(s=>s.key===key);
  if(from<0 || !sources.some(s=>s.key===targetKey))return;
  const [moved]=sources.splice(from,1),target=sources.findIndex(s=>s.key===targetKey);
  sources.splice(target+(after?1:0),0,moved);sourceOrderBusy=configWriteBusy=true;
  try{
    await api('/api/sources/order',{keys:sources.map(s=>s.key)});
    cfg={...cfg,sources};$('configText').value=JSON.stringify(cfg,null,2);
    fillSourceOptions(source);
    renderSourcePicker();configStatus('片源顺序已保存。');
  }catch(error){configStatus('排序未保存：'+error.message,true);}
  finally{sourceOrderBusy=configWriteBusy=false;renderManagedSources();}
}

let networkRender = 0, pairingTimer;
function clearPairingTimer(){clearInterval(pairingTimer);pairingTimer=undefined;}
async function loadPairingCards(generation){
  clearPairingTimer();
  const data=await api('/api/network/pair',{});
  if(generation!==networkRender || !$('advancedDialog').open)return;
  const cards=data.links.map(link=>{
    const card=el('div',undefined,'pairing-card'),image=el('img');image.src=link.image;
    image.alt='手机扫码免密观看';image.width=180;image.height=180;
    const info=el('div',undefined,'pairing-info'),label=el('strong','扫码直接观看'),address=el('code',link.address);
    const copy=el('button','复制免密链接');copy.type='button';
    copy.onclick=async()=>{try{await navigator.clipboard.writeText(link.url);$('networkNotice').textContent='免密链接已复制，请在 5 分钟内使用。';}catch{$('networkNotice').textContent='复制失败，请用手机扫描二维码。';}};
    info.append(label,el('p','手机与电脑连接同一 Wi-Fi，扫码后用浏览器打开。'),address,copy);card.append(image,info);return card;
  });
  if(!cards.length)cards.push(el('p','未找到局域网地址，请连接 Wi-Fi 后重新打开系统设置。'));
  const controls=el('div',undefined,'pairing-controls'),expiry=el('span'),refresh=el('button','刷新二维码');refresh.type='button';
  refresh.onclick=async()=>{refresh.disabled=true;try{await loadPairingCards(generation);}catch(error){$('networkNotice').textContent=error.message;refresh.disabled=false;}};
  controls.append(expiry,refresh);$('networkAddresses').replaceChildren(...cards,controls);
  const deadline=Date.now()+data.expires_in*1000;
  const update=()=>{const remaining=Math.max(0,Math.ceil((deadline-Date.now())/1000));
    expiry.textContent=remaining?'二维码 '+Math.floor(remaining/60)+':'+String(remaining%60).padStart(2,'0')+' 后失效 · 仅可使用一次':'二维码已过期，请刷新';
    if(!remaining){clearPairingTimer();for(const card of cards)card.classList.add('pairing-expired');}
  };update();pairingTimer=setInterval(update,1000);
}
async function renderNetworkSettings(data){
  const generation=++networkRender;clearPairingTimer();
  $('networkEnabled').checked=data.enabled;$('networkPort').value=data.port;
  $('networkPassword').value='';$('networkPassword').placeholder=data.password_set?'留空保留原密码':'选填；不设置可扫码进入';
  $('networkAddresses').replaceChildren();
  $('networkNotice').textContent=data.error || (data.enabled?'手机访问已开启，扫码免密进入。':'手机访问已关闭。');
  if(data.enabled)await loadPairingCards(generation);
}
let updateTimer=null, updateRequest=0, dismissedUpdate='';
function renderUpdate(state){
  $('appVersion').textContent=`当前版本 ${state.current}${state.latest?' · 最新版本 '+state.latest:''}`;
  const busy=['checking','downloading','opening','opened'].includes(state.phase);
  $('checkUpdate').disabled=busy || !state.configured;
  $('installUpdate').hidden=!['available','downloading','opening','opened'].includes(state.phase);
  $('installUpdate').disabled=busy;
  $('updateHelp').hidden=$('installUpdate').hidden;
  const available=state.phase==='available';
  const copy=$('copyUpdateURL');
  copy.hidden=!available || !state.manual_url;
  copy.onclick=copy.hidden?null:async()=>{
    try{
      await navigator.clipboard.writeText(state.manual_url);
      $('updateNotice').textContent='已复制安装包链接，可粘贴到浏览器中下载。';
    }catch{
      $('updateNotice').textContent='请手动复制下载链接：'+state.manual_url;
    }
  };
  $('appVersion').dataset.latest=state.latest || '';
  $('updateBadge').hidden=!available;
  $('updateBanner').hidden=!available || state.latest===dismissedUpdate;
  $('updateSummary').textContent=available?'发现新版本 '+state.latest:'';
  $('updateProgress').hidden=state.phase!=='downloading';
  if(state.progress===null)$('updateProgress').removeAttribute('value');else $('updateProgress').value=state.progress;
  $('updateNotes').textContent=state.notes || '';$('updateNotes').hidden=!state.notes;
  $('updateNotice').textContent=state.message || ({
    idle:state.configured?'点击检查是否有新版本。':'尚未配置更新服务器，请联系发布者获取新版安装包。',
    checking:'正在检查新版本…',latest:'当前已是最新版本。',available:'发现新版本，可选择更新。',
    downloading:state.progress===null?'正在下载更新…':`正在下载更新… ${state.progress}%`,opening:'下载完成，正在打开安装程序…',opened:'安装程序已打开，应用即将退出，请完成安装。'
  }[state.phase] || '检查更新失败，请重试。');
}
async function runUpdate(action){
  clearTimeout(updateTimer);
  const request=++updateRequest;
  if(!window.desktopApp?.updates){
    try{const health=await api('/api/health');$('appVersion').textContent='当前版本 '+health.version;}catch{$('appVersion').textContent='当前版本读取失败';}
    $('checkUpdate').hidden=true;$('updateNotice').textContent='请在桌面安装版中检查和安装更新。';return;
  }
  if(action!=='status'){
    $('copyUpdateURL').hidden=true;
    $('checkUpdate').disabled=$('installUpdate').disabled=true;
    $('updateNotice').textContent=action==='check'?'正在检查新版本…':'正在下载更新…';
  }
  try{
    const state=await window.desktopApp.updates[action]();
    if(request!==updateRequest)return;
    renderUpdate(state);
    if(['checking','downloading','opening'].includes(state.phase)){
      updateTimer=setTimeout(()=>runUpdate('status'),state.phase==='checking'?350:700);
    }
  }catch(error){
    if(request!==updateRequest)return;
    $('updateNotice').textContent=error.message;
    $('checkUpdate').disabled=false;
    $('installUpdate').hidden=true;
  }
}
$('dismissUpdate').onclick=()=>{
  dismissedUpdate=$('appVersion').dataset.latest;
  $('updateBanner').hidden=true;
};
$('viewUpdate').onclick=()=>{
  $('advanced').click();
  $('updateTitle').parentElement.scrollIntoView({block:'center'});
};
$('checkUpdate').onclick=()=>runUpdate('check');
$('installUpdate').onclick=()=>runUpdate('install');
async function loadDownloadSettings(){
  const input=$('downloadWorkers'), button=$('saveDownloadSettings'), notice=$('downloadSettingsNotice');
  input.disabled=button.disabled=true;
  notice.textContent='正在读取下载设置…';
  try{
    const settings=await api('/api/download/settings',{});
    input.value=settings.workers;
    input.max=settings.max_workers;
    notice.textContent='';
    input.disabled=button.disabled=false;
  }catch(error){notice.textContent=error.message;}
}
$('downloadSettingsForm').onsubmit=async event=>{
  event.preventDefault();
  const input=$('downloadWorkers'), button=$('saveDownloadSettings'), notice=$('downloadSettingsNotice');
  input.disabled=button.disabled=true;
  try{
    const settings=await api('/api/download/settings/save',{workers:Number(input.value)});
    input.value=settings.workers;
    notice.textContent='下载设置已保存。';
  }catch(error){notice.textContent=error.message;}
  finally{input.disabled=button.disabled=false;}
};
$('advanced').onclick=async()=>{
  $('advancedDialog').showModal();$('networkNotice').textContent='正在读取设置…';
  runUpdate('status');
  loadDownloadSettings();
  try{await renderNetworkSettings(await api('/api/network',{}));}catch(error){$('networkNotice').textContent=error.message;}
};
$('advancedDialog').addEventListener('close',()=>{++networkRender;clearPairingTimer();$('networkAddresses').replaceChildren();});
$('mobileLogout').onclick=async()=>{await stop();await api('/api/logout',{}).catch(()=>{});window.location.assign('/login');};
$('closeAdvanced').onclick=()=>$('advancedDialog').close();
$('networkForm').onsubmit=async event=>{
  event.preventDefault();$('saveNetwork').disabled=true;
  try{await renderNetworkSettings(await api('/api/network/save',{enabled:$('networkEnabled').checked,port:Number($('networkPort').value),password:$('networkPassword').value}));}
  catch(error){$('networkNotice').textContent=error.message;}finally{$('saveNetwork').disabled=false;}
};

function editSource(key) {
  const s=cfg.sources.find(s=>s.key===key);if(!s)return;
  editingKey=key;editorNew=false;
  $('editorTitle').textContent='编辑站源';$('editName').value=s.name || '';$('editKey').value=s.key;$('editType').value=s.type;$('editRuntime').value=s.runtime || (/drpy/i.test(s.path || '')?'drpy':'esm');
  $('editLocation').value=['api','jar','unsupported'].includes(s.type)?s.api || '':s.path || '';
  $('editExt').value=JSON.stringify(s.ext ?? {},null,2);
  $('editEnabled').checked=!flagOff(s.enabled);
  $('editSearchable').checked=!flagOff(s.searchable);
  $('deleteSource').disabled=false;$('useSource').disabled=key===source || !isSourceEnabled(s);
  renderManagedSources();renderParserOptions(s.parser || '');$('editParseMode').value=s.parse_mode || 'auto';typeHelp();
}
function newSource() {
  editingKey=null;editorNew=true;
  $('editorTitle').textContent='添加视频源';$('sourceForm').reset();$('editExt').value='{}';
  $('deleteSource').disabled=true;$('useSource').disabled=true;
  renderManagedSources();renderParserOptions('');typeHelp();$('editName').focus();
}
function typeHelp() {
  const type=$('editType').value;
  $('jsRuntimeField').hidden=type!=='js';
  $('sourceTypeBadge').textContent=type==='python'?'Python':type==='js'?'JavaScript':type==='jar'?'TVBox JAR':type==='unsupported'?'TVBox':'API';
  $('locationLabel').textContent=type==='api'?'接口地址':type==='jar'?'TVBox 类名或 JAR 地址':'本地路径或远程脚本地址';
  $('editLocation').required=!['jar','unsupported'].includes(type);
  $('editLocation').placeholder=type==='jar'?'csp_Demo':type==='unsupported'?'保留原始 TVBox 地址':type==='api'?'http://127.0.0.1:9979/api':type==='js'?'my_source.mjs 或 https://…/spider.js':'source_py/my_source.py 或 https://…/spider.py';
  $('editLocation').type=type==='api'?'url':'text';
  $('typeHelp').textContent=type==='api'?'填写影视 JSON API 地址，也可连接已运行的 drpy 服务。':type==='js'?($('editRuntime').value==='drpy'?'填写 drpy2 引擎地址；下方扩展配置填写带双引号的规则地址，例如："https://…/腾讯视频.js"。':'支持本地或远程 .js / .mjs，自动识别 Spider 和 CatPaw 站源。已内置 cheerio、@catpaw/pan 和 axios。使用 drpy2.min.js 时请选择 drpy2 引擎。'):
    '支持其他目录的完整文件路径（可用 ~/），或将文件放在 '+(sourceDirectory || '应用数据目录下的 source_py 文件夹')+' 后填写 source_py/文件名.py。也支持 HTTP(S) 脚本直链。';
  if(type==='jar')$('typeHelp').textContent='已保留 JAR、类名和扩展配置。当前版本尚未接入 JVM／Android 桥接，此源不在首页和搜索中运行。安装 Java 并不能直接运行依赖 Android 的 JAR。';
  if(type==='unsupported')$('typeHelp').textContent='此 TVBox 类型暂不能运行，原始配置已保留。可移除，或改为已有的脚本／接口。';
}
async function persistConfig(next, preferred=source) {
  if(configWriteBusy)throw Error('正在更新配置，请稍后重试。');
  configWriteBusy=true;
  try{
    const result=await api('/api/config',{config:next});
    cfg=result.config || next; cfg.parsers ||= []; $('configText').value=JSON.stringify(cfg,null,2); renderParsers();
    fillSources(preferred);
  }finally{configWriteBusy=false;}
}
$('sourceForm').onsubmit=async event=>{
  event.preventDefault();const button=$('saveSource');button.disabled=true;
  try{
    const key=$('editKey').value.trim(),name=$('editName').value.trim(),type=$('editType').value,location=$('editLocation').value.trim();
    if(!key || !name || (!location && !['jar','unsupported'].includes(type)))throw Error('请填写源名称、唯一标识和路径或地址');
    if(cfg.sources.some(s=>s.key===key&&(editorNew || s.key!==editingKey)))throw Error('此唯一标识已存在，请换一个');
    const ext=JSON.parse($('editExt').value.trim() || '{}');
    if(ext===null || (typeof ext!=='string'&&(typeof ext!=='object'||Array.isArray(ext))))throw Error('扩展配置需要 JSON 对象或字符串');
    const previous=cfg.sources.find(s=>s.key===editingKey)||{};
    const nextSource={...previous,key,name,type,ext,runtime:$('editRuntime').value,searchable:$('editSearchable').checked,parser:$('editParser').value,parse_mode:$('editParseMode').value};delete nextSource.api;delete nextSource.path;
    if($('editEnabled').checked!==!flagOff(previous.enabled))nextSource.enabled=$('editEnabled').checked;
    if(['api','jar','unsupported'].includes(type))nextSource.api=location;else nextSource.path=location;
    const entries=editorNew?[...cfg.sources,nextSource]:cfg.sources.map(s=>s.key===editingKey?nextSource:s);
    const preferred=editorNew || source===editingKey?key:source;
    await persistConfig({...cfg,sources:entries},preferred);editSource(key);
    configStatus('已保存「'+name+'」。'+(sourceUnavailable(nextSource)?'配置已保留，当前不能运行。':!isSourceEnabled(nextSource)?'此源已禁用。':''));
  }catch(e){configStatus('保存失败：'+e.message,true);}finally{button.disabled=false;}
};
$('deleteSource').onclick=async()=>{
  if(editorNew || !editingKey)return;
  const backup=structuredClone(cfg),removed=cfg.sources.find(s=>s.key===editingKey),key=editingKey;
  try{
    await persistConfig({...cfg,sources:cfg.sources.filter(s=>s.key!==key)},source===key?cfg.sources.find(s=>s.key!==key)?.key:source);
    const first=cfg.sources[0];if(first)editSource(first.key);else newSource();
    configStatus('已移除「'+removed.name+'」。');
    const undo=el('button','撤销');undo.type='button';undo.className='text-button';undo.style.marginLeft='12px';
    undo.onclick=async()=>{try{await persistConfig(backup,key);editSource(key);configStatus('已恢复站源。');}catch(e){configStatus(e.message,true);}};
    $('configStatus').append(undo);
  }catch(e){configStatus('移除失败：'+e.message,true);}
};
$('useSource').onclick=()=>{if(cfg.sources.some(s=>s.key===editingKey && isSourceEnabled(s))){$('source').value=editingKey;loadSource();$('configDialog').close();}};
async function stageImport(config) {
  const result=await api('/api/config/normalize',typeof config==='string'?{text:config}:{config});
  const imported=result.config;
  $('configText').value=JSON.stringify(imported,null,2);
  $('advancedConfig').open=true;
  configStatus('已读取 '+imported.sources.length+' 个站源、'+imported.parsers.length+' 个解析接口。点击「保存完整配置」后替换当前配置。 '+(result.warnings || []).join(' '));
  $('advancedConfig').scrollIntoView({behavior:'smooth',block:'nearest'});
}
$('importConfigButton').onclick=()=>$('importConfig').click();
$('importConfig').onchange=async()=>{try{const f=$('importConfig').files[0];if(f)await stageImport(await f.text());}catch(e){configStatus(e.message,true);}finally{$('importConfig').value='';}};
$('exportConfig').onclick=()=>{
  const blob=new Blob([JSON.stringify(cfg,null,2)],{type:'application/json;charset=utf-8'});
  const url=URL.createObjectURL(blob),link=el('a');link.href=url;link.download='tvbox-config-'+new Date().toISOString().slice(0,10)+'.json';
  document.body.append(link);link.click();link.remove();setTimeout(()=>URL.revokeObjectURL(url),1000);
  configStatus('配置已导出，包含站源、解析接口及其扩展配置。');
};
$('importRemoteButton').onclick=()=>{$('remoteImportPanel').hidden=!$('remoteImportPanel').hidden;if(!$('remoteImportPanel').hidden)$('remoteConfigUrl').focus();};
$('loadRemoteConfig').onclick=async()=>{
  const button=$('loadRemoteConfig');button.disabled=true;configStatus('正在读取远程配置…');
  try{const result=await api('/api/config/import',{url:$('remoteConfigUrl').value.trim()});await stageImport(result.config);}
  catch(e){configStatus('读取失败：'+e.message,true);}finally{button.disabled=false;}
};
$('saveConfig').onclick=async()=>{const button=$('saveConfig');button.disabled=true;try{const result=await api('/api/config/normalize',{text:$('configText').value});await persistConfig(result.config);if(cfg.sources[0])editSource(cfg.sources[0].key);else newSource();configStatus('完整配置已保存。 '+(result.warnings || []).join(' '));}catch(e){configStatus('保存失败：'+e.message,true);}finally{button.disabled=false;}};
$('settings').onclick=$('footerSources').onclick=openSources;
$('closeSettings').onclick=()=>$('configDialog').close();$('addSource').onclick=()=>{configStatus('');newSource();};$('editType').onchange=typeHelp;$('editRuntime').onchange=typeHelp;
$('source').onchange=()=>{browse();loadSource();};
function browse(){
  if($('playerSection').hidden)return;
  stop();
  $('playerSection').hidden=true;
  window.scrollTo(0,browseY);
}
$('home').onclick=$('brandHome').onclick=()=>{
  browse();
  if(view.action!=='home')selectView('home',{});
  window.scrollTo(0,0);
};
$('welcomeDirect').onclick=()=>$('directOpen').click();
$('quickSubscription').onclick=()=>{openSources();showSourceTab('subscribe');$('subscriptionUrl').focus();};
$('quickRemote').onclick=()=>{openSources();showSourceTab('import');$('remoteImportPanel').hidden=false;$('remoteConfigUrl').focus();};
$('quickFile').onclick=()=>{openSources();showSourceTab('import');$('importConfig').click();};
$('backBrowse').onclick=browse;
$('searchForm').onsubmit=e=>{e.preventDefault();submitSearch($('keyword').value);};
$('prev').onclick=()=>{if(page>1){page--;load();$('catalog').scrollIntoView({behavior:'smooth'});}};
$('next').onclick=()=>{page++;load();$('catalog').scrollIntoView({behavior:'smooth'});};
$('refreshList').onclick=()=>load(true);
function updateLineResume(){
  const line=lines[Number($('line').value)],origin=lines.find(item=>item.episodes.includes(episode));
  const match=origin && line!==origin && playbackRecord?.started && !playbackRecord.completed &&
    playbackLive!==true && Number.isFinite(video.duration) && video.duration>0?
    matchingEpisode({origin,target:episode},line):null;
  const resume=$('resumeLine');
  resume.hidden=!match;
  if(match){
    resume.textContent='接着播放 · '+match.name;
    resume.onclick=()=>{
      const saved={position:video.previewTime ?? video.currentTime,duration:video.duration};
      selectEpisode(line,match);
      resolveEpisode(line,match,saved);
    };
  }
  return match;
}
$('line').onchange=()=>{
  const line=lines[Number($('line').value)],match=updateLineResume();
  // Browsing another episode list should not disable recovery for the
  // video that is still playing. Only cancel an outstanding resolution.
  if(routeAttempt?.stage==='resolving'){
    cancelRouteRetry();episodeRequest++;episode=null;
    setBuffering(false);status('选择集数开始播放');
  }
  const index=line.episodes.indexOf(match || episode);
  episodePage=index>=0?Math.floor(index/EPISODES_PER_PAGE):0;
  renderEpisodes();
};
$('mode').onchange=()=>{if(desktopPlaybackEnabled()){applyPlaybackPolicy();return;}if(original){if(routeAttempt)routeAttempt.mode=$('mode').value;const selection=episodeRequest;startMode().catch(e=>{if(selection===episodeRequest)playbackFailed(playingEpoch,e.message);});}};
$('directOpen').onclick=()=>{$('directError').textContent='';$('directDialog').showModal();};
$('closeDirect').onclick=()=>$('directDialog').close();
async function submitVideo(input){
  const submit=$('directForm').querySelector('button');
  if(submit.disabled)return;
  submit.disabled=$('localOpen').disabled=$('openLocal').disabled=true;
  $('directError').textContent='';
  try{
    if(input===null)throw Error('请输入视频链接或选择文件');
    if(/^https?:\/\//i.test(input)){
      $('directDialog').close();await playDirect(input);
    }else if(!$('openLocal').hidden){
      await playLocal(input);
    }else throw Error('请输入 HTTP 或 HTTPS 视频链接');
  }catch(err){
    if(!$('directDialog').open)$('directDialog').showModal();
    $('directError').textContent=err.message;
  }finally{submit.disabled=$('localOpen').disabled=$('openLocal').disabled=false;}
}
$('localOpen').onclick=$('openLocal').onclick=()=>submitVideo('');
$('directForm').onsubmit=e=>{e.preventDefault();submitVideo($('directUrl').value.trim() || null);};
$('directUrl').oninput=()=>$('directError').textContent='';
video.addEventListener('error',()=>{if(video.error){if([3,4].includes(video.error.code) && original)recoverCodec(playingEpoch,'mediaDecodeError');else playbackFailed(playingEpoch,'浏览器无法播放这条线路');}});
video.addEventListener('loadedmetadata',()=>{if(video.videoWidth)status(playbackLabel());});
$('historyOpen').onclick=async()=>{$('historyDialog').showModal();await saveHistory();await loadHistory();};
$('playbackSettings').onclick=openPlaybackSettings;
$('closePlaybackSettings').onclick=()=>{settingsEditorSeq++;$('playbackSettingsDialog').close();};
$('skipScope').onchange=fillSkipForm;
$('playbackSettingsForm').onsubmit=async event=>{
  event.preventDefault();if(!settingsEditing)return;
  const intro=Number($('skipIntro').value),outro=Number($('skipOutro').value),scope=$('skipScope').value;
  if($('skipEnabled').checked && scope==='video' && skipIdentity(settingsEditing)===skipIdentity(playbackRecord)
      && Number.isFinite(video.duration) && video.duration>0 && intro+outro>=video.duration){
    $('playbackSettingsNotice').textContent='片头和片尾时长之和需要小于本集时长。';return;
  }
  try{
    settingsData=await api('/api/playback-settings',{...settingsEditing,scope,intro,outro,enabled:$('skipEnabled').checked});
    await updateActiveSkip();$('playbackSettingsNotice').textContent='已保存，'+(scope==='video'?'当前影片的所有集数':'全局默认')+'将使用此设置。';
  }catch(error){$('playbackSettingsNotice').textContent=error.message;}
};
$('resetPlaybackSettings').onclick=async()=>{
  if(!settingsEditing)return;
  try{
    const specific=$('skipScope').value==='video';
    settingsData=await api('/api/playback-settings/reset',specific?settingsEditing:{});
    if(!specific)settingsData=await api('/api/playback-settings/get',settingsEditing);
    await updateActiveSkip();fillSkipForm();$('playbackSettingsNotice').textContent=specific?'已恢复为全局默认设置。':'全局默认已恢复为不跳过片头片尾。';
  }catch(error){$('playbackSettingsNotice').textContent=error.message;}
};
window.addEventListener('scroll',hideEpisodeTooltip,true);window.addEventListener('resize',hideEpisodeTooltip);
// Closing the macOS main window is a hide action. Stop the hidden player's
// decoder and media buffers unless the viewer deliberately moved playback to
// picture-in-picture. The keepalive snapshot makes this independent of any
// foreground history request that may still be waiting on the local server.
window.addEventListener('windowclose',()=>{
  if(inPiP())return;
  saveHistory(true);
  stop({fast:true}).catch(()=>{});
});
$('quitApp').onclick=async()=>{
  try{await stop();if(window.desktopApp){await window.desktopApp.quit();return;}await api('/api/quit',{});$('quitApp').disabled=true;note('好看视频已退出，可以关闭此页面。');}
  catch(error){note('退出失败：'+error.message);}
};
$('closeHistory').onclick=()=>$('historyDialog').close();
$('moreHistory').onclick=()=>loadHistory(true);
$('clearHistory').onclick=()=>$('clearHistoryDialog').showModal();
$('cancelClear').onclick=()=>$('clearHistoryDialog').close();
$('confirmClear').onclick=async()=>{
  $('clearHistoryDialog').close();
  $('clearHistory').disabled=true;
  try{await removeHistory();}
  catch(error){$('clearHistory').disabled=false;$('historyNotice').textContent=error.message;}
};
window.addEventListener('pagehide',()=>{saveHistory(true);if(job)fetch('/api/stop',{method:'POST',headers:{'Content-Type':'application/json','X-TVBox-Token':token},body:JSON.stringify({job}),keepalive:true});});
init().catch(e=>note(e.message));

let editingParser=null;
function renderParserOptions(selected=$('editParser').value) {
  const make=(value,label)=>{const o=el('option',label);o.value=value;return o;};
  $('editParser').replaceChildren(make('','跟随默认解析'),make('none','不使用外部解析'),...(cfg.parsers || []).map(p=>{const o=make(p.key,(p.name || p.key)+(p.type==='unsupported'?'（暂不支持）':''));o.disabled=p.type==='unsupported';return o;}));
  if([...$('editParser').options].some(o=>o.value===selected))$('editParser').value=selected;
}
function renderParsers() {
  renderParserOptions();
  const defaultOption=el('option','不设置默认接口');defaultOption.value='';
  $('defaultParser').replaceChildren(defaultOption,...(cfg.parsers || []).map(p=>{const o=el('option',(p.name || p.key)+(p.type==='unsupported'?'（暂不支持）':''));o.value=p.key;o.disabled=p.type==='unsupported';return o;}));
  $('defaultParser').value=cfg.default_parser || '';
  const items=(cfg.parsers || []).map(p=>{
    const row=el('div',undefined,'parser-item'),info=el('div',undefined,'parser-item-info');
    info.append(el('strong',(p.name || p.key)+(cfg.default_parser===p.key?' · 默认':'')),el('small',(p.type==='unsupported'?'TVBox 扩展解析 · 暂不支持':p.type==='web'?'网页播放器':'JSON 接口')+' · '+p.url));
    const edit=el('button','编辑');edit.type='button';edit.onclick=()=>editParser(p);
    edit.disabled=p.type==='unsupported';if(edit.disabled)edit.title='原始配置保留在高级 JSON 中，可改用网页或 JSON 解析';
    const remove=el('button','移除');remove.type='button';remove.className='danger-button';
    remove.onclick=async()=>{
      try{
        const next={...cfg,parsers:cfg.parsers.filter(x=>x.key!==p.key),sources:cfg.sources.map(s=>s.parser===p.key?{...s,parser:'',parse_mode:'auto'}:s)};
        if(next.default_parser===p.key)next.default_parser='';
        await persistConfig(next);$('parserForm').hidden=true;
        configStatus('已移除解析接口「'+p.name+'」，引用此接口的站源已恢复跟随默认。');
      }catch(e){configStatus(e.message,true);}
    };
    row.append(info,edit,remove);return row;
  });
  $('parserList').replaceChildren(...(items.length?items:[el('p','尚未添加解析接口。点击「添加解析」填写接口地址。','parser-empty')]));
}
function editParser(p) {
  editingParser=p?.key || null;
  $('parserForm').hidden=false;$('parserEditorTitle').textContent=p?'编辑解析接口':'添加解析接口';
  $('parserName').value=p?.name || '';$('parserType').value=p?.type || 'json';$('parserUrl').value=p?.url || '';
  $('parserHeaders').value=JSON.stringify(p?.headers || {},null,2);
  $('parserForm').scrollIntoView({behavior:'smooth',block:'nearest'});$('parserName').focus();configStatus('');
}
$('addParser').onclick=()=>editParser(null);$('cancelParser').onclick=()=>$('parserForm').hidden=true;
$('defaultParser').onchange=async()=>{try{await persistConfig({...cfg,default_parser:$('defaultParser').value});configStatus('默认解析接口已保存。');}catch(e){configStatus(e.message,true);renderParsers();}};
$('parserForm').onsubmit=async event=>{
  event.preventDefault();const button=$('saveParser');button.disabled=true;
  try{
    const headers=JSON.parse($('parserHeaders').value.trim() || '{}');
    if(!headers || typeof headers!=='object' || Array.isArray(headers))throw Error('请求头需要是 JSON 对象');
    const key=editingParser || 'parser_'+Date.now().toString(36)+'_'+Math.random().toString(36).slice(2,6);
    const parser={...(cfg.parsers || []).find(p=>p.key===editingParser),key,name:$('parserName').value.trim(),url:$('parserUrl').value.trim(),type:$('parserType').value,headers};
    if(!parser.name || !parser.url)throw Error('请填写解析名称和地址');
    const entries=editingParser?cfg.parsers.map(p=>p.key===editingParser?parser:p):[...(cfg.parsers || []),parser];
    const next={...cfg,parsers:entries};
    await persistConfig(next);$('parserForm').hidden=true;
    configStatus('解析接口已保存。可在上方站源表单中选择该接口，或设为默认。');
  }catch(e){configStatus('保存失败：'+e.message,true);}finally{button.disabled=false;}
};
