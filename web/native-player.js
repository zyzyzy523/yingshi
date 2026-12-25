'use strict';
// The desktop engines share one control bar. The active media adapter owns
// playback, while the bar owns drag previews and fullscreen visibility.
class DesktopPlaybackControls {
 constructor(controls,viewport){
  this.element=controls;
  this.viewport=viewport;
  this.seek=controls.querySelector('[data-native="seek"]');
  this.volume=controls.querySelector('[data-native="volume"]');
  this.pause=controls.querySelector('[data-native="pause"]');
  this.time=controls.querySelector('[data-native="time"]');
  this.expand=controls.querySelector('[data-native="fullscreen"]');
  this.repair=controls.querySelector('[data-native="repair"]');
  this.pause.onclick=()=>{
   if(this.seekPreview?.toggleWhileWaiting()){this.render();this.reveal();return;}
   if(this.media.paused)this.play();
   else this.media.pause();
   this.render();
   this.reveal();
  };
  this.seek.oninput=()=>{
   this.dragging=true;
   this.render();
  };
  this.seek.onchange=()=>{
   this.dragging=false;
   this.media.currentTime=Number(this.seek.value);
   this.render();
  };
  this.seek.onpointercancel=()=>{this.dragging=false;this.render();};
  this.volume.oninput=()=>{
   this.media.muted=false;
   this.media.volume=Number(this.volume.value)/100;
   this.fillRange(this.volume,Number(this.volume.value),100);
  };
  this.expand.onclick=()=>this.fullscreen();
  viewport.addEventListener('pointermove',()=>this.reveal());
  viewport.addEventListener('pointerdown',()=>{this.pointerDown=true;this.reveal();});
  const release=()=>{this.pointerDown=false;this.reveal();};
  window.addEventListener('pointerup',release);
  window.addEventListener('pointercancel',release);
  controls.addEventListener('pointerenter',()=>{this.overControls=true;this.reveal();});
  controls.addEventListener('pointerleave',()=>{this.overControls=false;this.reveal();});
  controls.addEventListener('focusin',()=>this.reveal());
  controls.addEventListener('focusout',()=>this.reveal());
 }
 show(media,{play,fullscreen,expanded,resize,repair,autoHide=true,seekPreview=null}){
  this.seekPreview=seekPreview;
  this.media=media;
  this.play=play;
  this.fullscreen=fullscreen;
  this.resize=resize;
  this.autoHide=autoHide;
  this.repair.hidden=!repair;
  this.repair.onclick=repair || null;
  this.element.hidden=false;
  this.viewport.classList.add('native-active');
  this.setFullscreen(expanded);
  this.render();
 }
 hide(){
  clearTimeout(this.hideTimer);
  this.pointerDown=this.overControls=this.dragging=false;
  this.media=null;
  this.element.hidden=true;
  this.viewport.classList.remove('native-active');
  this.setHidden(false);
  this.resize=null;
 }
 setFullscreen(active){
  this.expanded=Boolean(active);
  this.expand.setAttribute('aria-label',active?'退出全屏':'全屏');
  this.reveal();
 }
 setHidden(hidden){
  this.hidden=hidden;
  this.viewport.classList.toggle('native-controls-hidden',hidden);
  this.element.setAttribute('aria-hidden',String(hidden));
  this.resize?.();
 }
 reveal(){
  if(!this.media)return;
  if(this.hidden)this.setHidden(false);
  clearTimeout(this.hideTimer);
  if(!this.expanded || !this.autoHide || this.media.paused)return;
  this.hideTimer=setTimeout(()=>{
   if(this.media.paused || this.dragging || this.pointerDown || this.overControls ||
      document.querySelector('dialog[open]') || this.element.querySelector(':focus-visible'))return;
   this.setHidden(true);
  },3000);
 }
 clock(value){
  const n=Math.max(0,Math.floor(value || 0));
  const minutes=Math.floor(n/60);
  const prefix=n>=3600?Math.floor(n/3600)+':'+String(minutes%60).padStart(2,'0'):String(minutes);
  return prefix+':'+String(n%60).padStart(2,'0');
 }
 fillRange(input,value,max){
  const percent=max>0?Math.max(0,Math.min(100,value/max*100)):0;
  input.style.setProperty('--played',percent+'%');
 }
 render(){
  if(!this.media)return;
  const duration=Number.isFinite(this.media.duration)?this.media.duration:0;
  const position=this.dragging?Number(this.seek.value):this.media.previewTime ?? this.media.currentTime;
  this.seek.max=String(duration || 1);
  this.seek.disabled=duration<=0;
  if(!this.dragging)this.seek.value=String(position);
  this.fillRange(this.seek,position,duration);
  const label=this.clock(position)+' / '+this.clock(duration);
  this.time.textContent=label;
  this.seek.setAttribute('aria-valuetext',label);
  const volume=this.media.muted?0:Math.round(this.media.volume*100);
  this.volume.value=String(volume);
  this.fillRange(this.volume,volume,100);
  const paused=this.media.paused && !this.seekPreview?.resumeWhenReady;
  this.pause.textContent=paused?'▶':'Ⅱ';
  this.pause.setAttribute('aria-label',paused?'播放':'暂停');
 }
}

// A small media-element adapter keeps history, resume and intro/outro logic shared.
class NativeVideoController {
 constructor({bridge,element,controls,viewport,status,fullscreen,onError=status,onFullscreen=()=>{},onVODPart}){
  this.bridge=bridge;this.element=element;this.controls=controls;this.viewport=viewport;this.status=status;this.onError=onError;this.onFullscreen=onFullscreen;
  this.fullscreenActive=false;this.pendingPause=null;
  this.fullscreen=async value=>{
   const previous=this.fullscreenActive,next=value===undefined?!previous:Boolean(value);
   if(next && this.pip)this.setPiP(false);
   if(!bridge.waitForFullscreenEvent)this.setFullscreen(next);
   try{await fullscreen(next);}catch{this.setFullscreen(previous);this.status('全屏切换失败，请重试。');}
  };
  this.active=false;this.pip=false;this.session=0;this.state={position:0,duration:0,paused:true,width:0,height:0,volume:100,speed:1};
  this.metadata=false;this.started=false;this.ended=false;this.boundsTimer=null;this.pendingSeek=null;
  const owner=this;
  this.media={
   get currentTime(){return owner.state.position;},set currentTime(value){owner.control('seek',value);},
   get duration(){return owner.state.duration;},get paused(){return owner.pendingPause?.value ?? owner.state.paused;},get seeking(){return Boolean(owner.state.seeking);},
   get previewTime(){return owner.pendingSeek?.target;},
   get volume(){return owner.state.volume/100;},
   set volume(value){owner.state.volume=Math.round(value*100);owner.control('volume',owner.state.volume);},
   get videoWidth(){return owner.state.width;},get videoHeight(){return owner.state.height;},
   get readyState(){return owner.state.width?4:0;},get error(){return null;},
   get buffered(){return {length:0};},
   play(){return owner.control('pause',false);},pause(){owner.control('pause',true);}
  };
  this.unsubscribe=bridge.subscribe(event=>event.type==='vodPart'?onVODPart?.(event):this.receive(event));
  // Coalesce scroll/resize bursts: at most ~20 bounds updates per second,
  // always with the latest rectangle.
  this.scheduleBounds=()=>{if(this.boundsTimer)return;this.boundsTimer=setTimeout(()=>{this.boundsTimer=null;this.syncBounds();},50);};
  window.addEventListener('resize',this.scheduleBounds);window.addEventListener('scroll',this.scheduleBounds,true);
  document.addEventListener('visibilitychange',this.scheduleBounds);
  viewport.addEventListener('dblclick',event=>{
   if(!this.active || this.controls.element.contains(event.target))return;
   event.preventDefault();this.fullscreen();
  });
  this.resize=new ResizeObserver(this.scheduleBounds);this.resize.observe(viewport);
  this.mutations=new MutationObserver(this.scheduleBounds);this.mutations.observe(document.body,{subtree:true,attributes:true,attributeFilter:['open','hidden','class']});
  document.addEventListener('keydown',event=>{
   if(this.active && event.key==='Escape' && this.fullscreenActive){
    event.preventDefault();this.fullscreen(false);return;
   }
   if(!this.active || document.querySelector('dialog[open]') || /INPUT|TEXTAREA|SELECT/.test(event.target.tagName) || (event.code==='Space' && event.target.tagName==='BUTTON'))return;
   this.controls.reveal();
   if(event.code==='Space'){event.preventDefault();this.control('pause',!this.media.paused);}
   else if(event.key==='ArrowRight' || event.key==='ArrowLeft'){
    event.preventDefault();
    this.control('seek',(this.pendingSeek?.target ?? this.state.position)+(event.key==='ArrowRight'?10:-10));
   }
   else if(event.key.toLowerCase()==='f'){event.preventDefault();this.fullscreen();}
  });
 }
 setFullscreen(value){
  this.fullscreenActive=Boolean(value);
  this.onFullscreen(this.fullscreenActive);
  this.controls.setFullscreen(this.fullscreenActive);
  this.scheduleBounds();
 }
 emit(name){this.element.dispatchEvent(new Event(name));}
 async load(url,start,session){
  this.pendingPause=null;
  this.active=true;this.session=session;this.seekSeq=0;this.metadata=false;this.started=false;this.ended=false;
  this.pendingSeek=null;
  this.state={position:start,duration:0,paused:false,width:0,height:0,volume:this.state.volume,speed:this.state.speed};
  this.element.hidden=true;
  this.controls.show(this.media,{
   play:()=>this.media.play(),fullscreen:()=>this.fullscreen(),expanded:this.fullscreenActive,
   resize:()=>this.syncBounds(),autoHide:this.bridge.canHideControls,
   repair:this.bridge.browserRetryOnBlackScreen && !url.startsWith('file:')?()=>this.onError('画面黑屏',session):null
  });
  this.syncBounds();
  try{await this.bridge.load({url,start,session});if(this.active && this.session===session)this.scheduleBounds();}
  catch(error){if(this.session===session)await this.stop();throw error;}
 }
 setPiP(active){
  this.pip=Boolean(active && this.active);
  this.syncBounds();
  this.emit('pipchange');
 }
 async stop(){
  this.active=false;
  this.setPiP(false);
  this.pendingSeek=this.pendingPause=null;
  this.controls.hide();
  this.element.hidden=false;
  await this.bridge.stop();
 }
 control(action,value){
  if(!this.active)return Promise.resolve();
  let seeking=null, pause=null;
  if(action==='seek'){
   if(!Number.isFinite(value))return Promise.resolve();
   value=Math.max(0,this.state.duration>0?Math.min(value,this.state.duration):value);
   seeking={seq:++this.seekSeq,target:value,initial:this.state.position,expires:performance.now()+1500};
   this.pendingSeek=seeking;
   this.state.seeking=true;this.ended=false;this.controls.render();this.emit('seeking');
  }
  if(action==='pause'){
   // Show the requested action immediately. SSE may still contain a snapshot
   // captured before VLC processed the command.
   pause={value,expires:performance.now()+1500};
   this.pendingPause=pause;
   this.controls.render();
   if(value)this.emit('pause');
  }
  this.controls.reveal();
  const session=this.session;
  return this.bridge.control(action,value,session,seeking?.seq).catch(()=>{
   if(!this.active || session!==this.session)return;
   if(pause){
    if(this.pendingPause!==pause)return;
    this.pendingPause=null;
    this.controls.render();
    this.controls.reveal();
   }
   if(seeking && this.pendingSeek===seeking){
    this.pendingSeek=null;this.state.seeking=false;this.controls.render();this.emit('seeked');
   }
   this.status('播放器操作失败，请重新选择集数。');
  });
 }
 receive(event){
  if(event.type==='fullscreen'){
   if(!this.active)return;
   this.lastBounds=null;
   this.setFullscreen(Boolean(event.fullscreen));
   return;
  }
  if(!this.active || event.session!==this.session)return;
  if(event.type==='leavepip'){this.setPiP(false);return;}
  if(event.type==='pipseek'){
   if(this.pip && Number.isFinite(this.state.duration) && this.state.duration>0 && Number.isFinite(event.position)){
    this.control('seek',event.position);
   }
   return;
  }
  if(this.pendingSeek && event.seekSeq!==undefined && event.seekSeq<this.pendingSeek.seq)return;
  if(event.type==='pointer'){
   this.controls.pointerDown=Boolean(event.pressed);this.controls.overControls=false;
   this.controls.reveal();if(event.action==='doubleclick')this.fullscreen();return;
  }
  if(event.type==='error'){this.pendingSeek=null;this.state.seeking=false;this.onError(event.message,event.session);return;}
  if(event.type==='ended'){
   this.pendingPause=this.pendingSeek=null;
   this.state.seeking=false;this.state.paused=true;
   this.controls.render();this.controls.reveal();
   if(!this.ended){this.ended=true;this.emit('ended');}return;
  }
  if(event.type!=='state')return;
  const previous=this.state;
  const pause=this.pendingPause;
  if(pause && (event.paused===pause.value || event.ended || performance.now()>=pause.expires)){
   this.pendingPause=null;
  }
  const seek=this.pendingSeek;
  if(seek){
   const tolerance=Math.min(1.25,Math.max(.15,Math.abs(seek.target-seek.initial)/2));
   const arrived=Number.isFinite(event.position) && Math.abs(event.position-seek.target)<=tolerance;
   // A slow seek may take longer than the fallback for an imprecise
   // keyframe. Never dismiss the overlay mid-buffer just because time passed.
   const settled=arrived || performance.now()>=seek.expires;
   if(event.ended || (settled && !event.buffering && (event.frameReady!==false || !previous.width)))this.pendingSeek=null;
  }
  this.state={...this.state,...event,volume:previous.volume,seeking:Boolean(this.pendingSeek || event.seeking)};
  this.controls.render();
  if(previous.paused!==this.state.paused || (pause && !this.pendingPause))this.controls.reveal();
  if(!this.metadata && event.duration>0){this.metadata=true;this.emit('loadedmetadata');}
  if(previous.seeking && !this.state.seeking)this.emit('seeked');
  if(event.buffering && !previous.buffering)this.emit('waiting');
  const playable=event.audioOnly || (event.width>0 && event.frameReady!==false);
  if(!event.held && !event.idle && !event.paused && !this.media.paused && !event.buffering && !this.state.seeking && playable && (!this.started || previous.paused || previous.buffering || previous.seeking || previous.held)){
   this.started=true;this.emit('playing');
  }
  if(this.started && !event.held && !this.state.seeking)this.emit('timeupdate');
  if(event.ended && !this.ended){this.ended=true;this.emit('ended');}
 }
 label(){return '内置播放器'+(this.state.engine?' '+this.state.engine:'')+' · '+(this.state.hardware && this.state.hardware!=='no'?'硬件解码':'软件解码')+' · '+this.state.width+' × '+this.state.height;}
 syncBounds(){
  const rect=this.viewport.getBoundingClientRect();
  const expand=this.fullscreenActive && this.controls.hidden;
  const height=Math.max(0,rect.height-(expand?0:this.controls.element.offsetHeight));
  const inViewport=this.bridge.clipsToParent
   ?rect.right>0 && rect.left<window.innerWidth && rect.top+height>0 && rect.top<window.innerHeight
   :rect.top>=0 && rect.left>=0 && rect.right<=window.innerWidth+1 && rect.top+height<=window.innerHeight+1;
  const visible=this.active && (this.pip || (!document.hidden && !document.querySelector('dialog[open]') && rect.width>0 && height>0 && inViewport));
  const loading=this.active && this.viewport.dataset.loading==='seek';
  const value={x:rect.x,y:rect.y,width:rect.width,height,visible,loading,pip:this.pip,session:this.session,fit:this.viewport.dataset.fit};
  const identity=JSON.stringify(value);if(identity===this.lastBounds)return;this.lastBounds=identity;
  this.bridge.bounds(value).catch(()=>{
   if(this.lastBounds!==identity)return;
   this.lastBounds=null;
   if(this.pip){this.setPiP(false);this.status('画中画开启失败，请重试。');return;}
   if(this.active)setTimeout(this.scheduleBounds,250);
  });
 }
}
window.NativeVideoController=NativeVideoController;
