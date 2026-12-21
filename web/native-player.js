'use strict';
// A small media-element adapter keeps history, resume and intro/outro logic shared.
class NativeVideoController {
 constructor({bridge,element,controls,viewport,status,fullscreen,onError=status,onFullscreen=()=>{}}){
  this.bridge=bridge;this.element=element;this.controls=controls;this.viewport=viewport;this.status=status;this.onError=onError;this.onFullscreen=onFullscreen;
  this.fullscreenActive=false;this.controlsHidden=false;this.hideTimer=null;
  this.fullscreen=async value=>{
   const previous=this.fullscreenActive,next=value===undefined?!previous:Boolean(value);
   if(!bridge.waitForFullscreenEvent)this.setFullscreen(next);
   try{await fullscreen(next);}catch{this.setFullscreen(previous);this.status('全屏切换失败，请重试。');}
  };
  this.active=false;this.session=0;this.state={position:0,duration:0,paused:true,width:0,height:0,volume:100,speed:1};
  this.metadata=false;this.started=false;this.ended=false;this.boundsTimer=null;this.pendingSeek=null;
  const owner=this;
  this.media={
   get currentTime(){return owner.state.position;},set currentTime(value){owner.control('seek',value);},
   get duration(){return owner.state.duration;},get paused(){return owner.state.paused;},get seeking(){return Boolean(owner.state.seeking);},
   get videoWidth(){return owner.state.width;},get videoHeight(){return owner.state.height;},
   get readyState(){return owner.state.width?4:0;},get error(){return null;},
   get buffered(){return {length:0};},
   play(){return owner.control('pause',false);},pause(){owner.control('pause',true);}
  };
  this.unsubscribe=bridge.subscribe(event=>this.receive(event));
  this.controls.querySelector('[data-native="pause"]').onclick=()=>this.control('pause',!this.state.paused);
  const seek=this.controls.querySelector('[data-native="seek"]');
  seek.oninput=()=>{this.dragging=true;this.renderTime(Number(seek.value));this.fillRange(seek,Number(seek.value),this.state.duration);};
  seek.onchange=()=>{this.dragging=false;this.control('seek',Number(seek.value));};
  this.controls.querySelector('[data-native="volume"]').oninput=event=>{
   this.fillRange(event.target,Number(event.target.value),100);this.control('volume',Number(event.target.value));
  };
  this.controls.querySelector('[data-native="fullscreen"]').onclick=()=>this.fullscreen();
  this.repairButton=this.controls.querySelector('[data-native="repair"]');
  this.repairButton.hidden=!bridge.browserRetryOnBlackScreen;
  this.repairButton.onclick=()=>{
   if(this.active && bridge.browserRetryOnBlackScreen)this.onError('画面黑屏',this.session);
  };
  // Coalesce scroll/resize bursts: at most ~20 bounds updates per second,
  // always with the latest rectangle.
  this.scheduleBounds=()=>{if(this.boundsTimer)return;this.boundsTimer=setTimeout(()=>{this.boundsTimer=null;this.syncBounds();},50);};
  window.addEventListener('resize',this.scheduleBounds);window.addEventListener('scroll',this.scheduleBounds,true);
  document.addEventListener('visibilitychange',this.scheduleBounds);
  viewport.addEventListener('dblclick',event=>{
   if(!this.active || this.controls.contains(event.target))return;
   event.preventDefault();this.fullscreen();
  });
  viewport.addEventListener('pointermove',()=>this.revealControls());
  viewport.addEventListener('pointerdown',()=>{this.pointerDown=true;this.revealControls();});
  window.addEventListener('pointerup',()=>{this.pointerDown=false;this.revealControls();});
  controls.addEventListener('pointerenter',()=>{this.overControls=true;this.revealControls();});
  controls.addEventListener('pointerleave',()=>{this.overControls=false;this.revealControls();});
  controls.addEventListener('focusin',()=>this.revealControls());
  controls.addEventListener('focusout',()=>this.armControlsHide());
  this.resize=new ResizeObserver(this.scheduleBounds);this.resize.observe(viewport);
  this.mutations=new MutationObserver(this.scheduleBounds);this.mutations.observe(document.body,{subtree:true,attributes:true,attributeFilter:['open','hidden','class']});
  document.addEventListener('keydown',event=>{
   if(event.key==='Escape' && this.fullscreenActive){
    event.preventDefault();this.fullscreen(false);return;
   }
   if(!this.active || document.querySelector('dialog[open]') || /INPUT|TEXTAREA|SELECT/.test(event.target.tagName) || (event.code==='Space' && event.target.tagName==='BUTTON'))return;
   this.revealControls();
   if(event.code==='Space'){event.preventDefault();this.control('pause',!this.state.paused);}
   else if(event.key==='ArrowRight' || event.key==='ArrowLeft'){
    event.preventDefault();
    this.control('seek',(this.pendingSeek?.target ?? this.state.position)+(event.key==='ArrowRight'?10:-10));
   }
   else if(event.key.toLowerCase()==='f'){event.preventDefault();this.fullscreen();}
  });
 }
 setFullscreen(value){this.fullscreenActive=Boolean(value);this.onFullscreen(this.fullscreenActive);this.revealControls();this.scheduleBounds();}
 setControlsHidden(value){
  this.controlsHidden=Boolean(value);this.viewport.classList.toggle('native-controls-hidden',this.controlsHidden);
  this.controls.setAttribute('aria-hidden',String(this.controlsHidden));this.syncBounds();
 }
 revealControls(){
  if(!this.active)return;
  if(this.controlsHidden)this.setControlsHidden(false);
  this.armControlsHide();
 }
 armControlsHide(){
  clearTimeout(this.hideTimer);this.hideTimer=null;
  if(!this.active || !this.fullscreenActive || this.controlsHidden || !this.bridge.canHideControls)return;
  this.hideTimer=setTimeout(()=>{
   this.hideTimer=null;
   if(!this.active || !this.fullscreenActive || this.state.paused || this.dragging || this.pointerDown || this.overControls || document.querySelector('dialog[open]') || this.controls.querySelector(':focus-visible'))return;
   this.setControlsHidden(true);
  },3000);
 }
 emit(name){this.element.dispatchEvent(new Event(name));}
 async load(url,start,session){
  this.repairButton.hidden=!this.bridge.browserRetryOnBlackScreen || url.startsWith('file:');
  this.active=true;this.session=session;this.metadata=false;this.started=false;this.ended=false;
  this.pendingSeek=null;
  this.state={position:start,duration:0,paused:false,width:0,height:0,volume:this.state.volume,speed:this.state.speed};
  this.element.hidden=true;this.controls.hidden=false;this.viewport.classList.add('native-active');this.setControlsHidden(false);this.revealControls();this.render();
  try{await this.bridge.load({url,start,session});if(this.active && this.session===session)this.scheduleBounds();}
  catch(error){if(this.session===session)await this.stop();throw error;}
 }
 async stop(){
  this.active=false;clearTimeout(this.hideTimer);this.hideTimer=null;this.pointerDown=false;this.overControls=false;this.dragging=false;
  this.pendingSeek=null;
  this.controls.hidden=true;this.viewport.classList.remove('native-active');this.setControlsHidden(false);this.element.hidden=false;
  await this.bridge.stop();
 }
 control(action,value){
  if(!this.active)return Promise.resolve();
  let seeking=null;
  if(action==='seek'){
   if(!Number.isFinite(value))return Promise.resolve();
   value=Math.max(0,this.state.duration>0?Math.min(value,this.state.duration):value);
   seeking={target:value,initial:this.state.position,expires:performance.now()+8000};
   this.pendingSeek=seeking;
   this.state.seeking=true;this.ended=false;this.render();this.emit('seeking');
  }
  if(action==='pause'){this.state.paused=value;if(value)this.emit('pause');}
  this.revealControls();
  return this.bridge.control(action,value).catch(()=>{
   if(seeking && this.pendingSeek===seeking){
    this.pendingSeek=null;this.state.seeking=false;this.render();this.emit('seeked');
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
  if(event.type==='pointer'){
   this.pointerDown=Boolean(event.pressed);this.overControls=false;
   this.revealControls();if(event.action==='doubleclick')this.fullscreen();return;
  }
  if(event.type==='error'){this.onError(event.message,event.session);return;}
  if(event.type==='ended'){
   this.pendingSeek=null;this.state.seeking=false;
   if(!this.ended){this.ended=true;this.emit('ended');}return;
  }
  if(event.type!=='state')return;
  const previous=this.state;
  const seek=this.pendingSeek;
  if(seek){
   const tolerance=Math.min(1.25,Math.max(.15,Math.abs(seek.target-seek.initial)/2));
   const arrived=Number.isFinite(event.position) && Math.abs(event.position-seek.target)<=tolerance;
   if((arrived && !event.buffering) || event.ended || performance.now()>=seek.expires)this.pendingSeek=null;
  }
  this.state={...this.state,...event,seeking:Boolean(this.pendingSeek || event.seeking)};
  this.render();
  if(previous.paused!==this.state.paused)this.revealControls();
  if(!this.metadata && event.duration>0){this.metadata=true;this.emit('loadedmetadata');}
  if(previous.seeking && !this.state.seeking)this.emit('seeked');
  if(event.buffering && !previous.buffering)this.emit('waiting');
  const playable=event.audioOnly || (event.width>0 && event.frameReady!==false);
  if(!event.idle && !event.paused && !event.buffering && !this.state.seeking && playable && (!this.started || previous.paused || previous.buffering || previous.seeking)){
   this.started=true;this.emit('playing');
  }
  if(this.started && !this.state.seeking)this.emit('timeupdate');
  if(event.ended && !this.ended){this.ended=true;this.emit('ended');}
 }
 label(){return '内置播放器'+(this.state.engine?' '+this.state.engine:'')+' · '+(this.state.hardware && this.state.hardware!=='no'?'硬件解码':'软件解码')+' · '+this.state.width+' × '+this.state.height;}
 clock(value){const n=Math.max(0,Math.floor(value||0));return (n>=3600?Math.floor(n/3600)+':'+String(Math.floor(n/60)%60).padStart(2,'0'):String(Math.floor(n/60)))+':'+String(n%60).padStart(2,'0');}
 renderTime(position){this.controls.querySelector('[data-native="time"]').textContent=this.clock(position)+' / '+this.clock(this.state.duration);}
 fillRange(input,value,max){input.style.setProperty('--played',(max>0?Math.max(0,Math.min(100,value/max*100)):0)+'%');}
 render(){
  const seek=this.controls.querySelector('[data-native="seek"]');seek.max=String(this.state.duration||1);seek.disabled=!this.state.duration;
  const position=this.dragging?Number(seek.value):this.pendingSeek?.target ?? this.state.position;
  if(!this.dragging){seek.value=String(position);this.renderTime(position);this.fillRange(seek,position,this.state.duration);}
  seek.setAttribute('aria-valuetext',this.clock(position)+' / '+this.clock(this.state.duration));
  const volume=this.controls.querySelector('[data-native="volume"]');
  if(document.activeElement!==volume){volume.value=String(this.state.volume);this.fillRange(volume,this.state.volume,100);}
  const pause=this.controls.querySelector('[data-native="pause"]');pause.textContent=this.state.paused?'▶':'Ⅱ';pause.setAttribute('aria-label',this.state.paused?'播放':'暂停');
 }
 syncBounds(){
  const rect=this.viewport.getBoundingClientRect();
  const expand=this.fullscreenActive && this.controlsHidden;
  const height=Math.max(0,rect.height-(expand?0:this.controls.offsetHeight));
  const inViewport=this.bridge.clipsToParent
   ?rect.right>0 && rect.left<window.innerWidth && rect.top+height>0 && rect.top<window.innerHeight
   :rect.top>=0 && rect.left>=0 && rect.right<=window.innerWidth+1 && rect.top+height<=window.innerHeight+1;
  const visible=this.active && !document.hidden && !document.querySelector('dialog[open]') && rect.width>0 && height>0 && inViewport;
  const value={x:rect.x,y:rect.y,width:rect.width,height,visible,fit:this.viewport.dataset.fit};
  const identity=JSON.stringify(value);if(identity===this.lastBounds)return;this.lastBounds=identity;
  this.bridge.bounds(value).catch(()=>{});
 }
}
window.NativeVideoController=NativeVideoController;
