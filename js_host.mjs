// Persistent ESM CatVod adapter. Source code is trusted local executable code.
import {pathToFileURL} from 'node:url';
import {spawnSync} from 'node:child_process';
import readline from 'node:readline';
import * as nodeModule from 'node:module';
import {routeSpider} from './js_runtime/routes.mjs';
import {configureServer} from './js_runtime/server.mjs';
// Keep the JSON line protocol on a private writer; source code may write to
// process.stdout directly and must not corrupt replies.
const protocolWrite = process.stdout.write.bind(process.stdout);
const output = value => protocolWrite(JSON.stringify(value)+'\n');
process.stdout.write = (chunk, encoding, callback) => process.stderr.write(chunk, encoding, callback);
console.log = console.info = console.warn = (...args) => process.stderr.write(args.join(' ')+'\n');
globalThis.req = async (url, options={}) => {
  const response = await fetch(url, {method:options.method || 'GET',headers:options.headers,body:options.body || options.data,signal:AbortSignal.timeout(25000)});
  return {code:response.status,headers:Object.fromEntries(response.headers),content:await response.text()};
};
const isDrpy=process.argv[4]==='drpy';
if(isDrpy){
 const store=new Map();
 globalThis.joinUrl=(base,value)=>new URL(value,base || undefined).href;
 globalThis.pdfh=globalThis.pdfa=globalThis.pd=()=>{throw Error('当前 drpy 宿主支持 JSON/js 规则；HTML 选择器规则请通过配套 API 接入');};
 globalThis.local={get:(namespace,key)=>store.get(namespace+'\0'+key),set:(namespace,key,value)=>store.set(namespace+'\0'+key,value),delete:(namespace,key)=>store.delete(namespace+'\0'+key)};
 globalThis.print=globalThis.log=console.log;
 globalThis.req=(url,options={})=>{
  // process.argv[5] is the application executable; its drpy-http
  // subcommand performs the HTTP request and replies with JSON.
  const result=spawnSync(process.argv[5], ['drpy-http'],{input:JSON.stringify({url,options}),encoding:'utf8',timeout:65000,maxBuffer:16*1024*1024});
  if(result.error)throw result.error;
  let data;try{data=JSON.parse(result.stdout);}catch{throw Error('drpy HTTP bridge failed');}
  if(data.error)throw Error(data.error);
  return data;
 };
}
const names = {
 home: ['home','homeContent'], category: ['category','categoryContent'],
 search: ['search','searchContent'], detail: ['detail','detailContent'],
 play: ['play','playerContent'], proxy: ['localProxy','proxy']
};
let spider, loadError;
try {
 const ext=JSON.parse(process.argv[3] || '{}');
 if (!isDrpy) {
  configureServer(ext);
  const loader = new URL('./js_runtime/loader.mjs', import.meta.url);
  if (nodeModule.registerHooks) nodeModule.registerHooks(await import(loader));
  else if (nodeModule.register) nodeModule.register(loader);
 }
 const mod=await import(pathToFileURL(process.argv[2]));
 spider=mod.__jsEvalReturn || mod.default || mod.spider;
 if (!spider) throw Error('JS 需 export default / __jsEvalReturn Spider；drpy 规则需配套 drpy 服务并以 api 源接入');
 if (typeof spider==='function') spider=new spider();
 // A conventional Spider (including a search-only one) may have its own api helper.
 if (!isDrpy && typeof spider.api==='function' &&
     !Object.values(names).flat().some(name => typeof spider[name]==='function')) {
  spider=await routeSpider(spider);
 }
 await spider.init?.(ext);
} catch(e) { loadError=e.message; }
for await(const line of readline.createInterface({input:process.stdin,crlfDelay:Infinity})) {
 try {
  if(loadError)throw Error(loadError);
  const {action,params}=JSON.parse(line);
  const p=params || {};
  const name=names[action]?.find(k=>typeof spider[k]==='function');
  if(!name)throw Error('JS 源缺少 '+action+' 接口');
  let args;
  if(action==='home')args=[true];
  if(action==='category')args=[p.tid,String(p.pg||1),true,p.extend||{}];
  if(action==='search')args=[p.keyword,false,String(p.pg||1)];
  if(action==='detail')args=isDrpy?[p.id]:[[p.id]];
  if(action==='play')args=[p.flag||'',p.id,[]];
  if(action==='proxy')args=[p];
  let result=await spider[name](...args);
  if(typeof result==='string')result=JSON.parse(result);
  if(action==='proxy' && Array.isArray(result) && (result[2] instanceof Uint8Array || result[2] instanceof ArrayBuffer)){
   if(result[2].byteLength>64*1024*1024)throw Error('视频分片过大');
   result[2]={base64:Buffer.from(result[2]).toString('base64')};
  }
  if(isDrpy && action==='home' && !result.list?.length && spider.homeVod){
   let recommendations=await spider.homeVod();
   if(typeof recommendations==='string')recommendations=JSON.parse(recommendations);
   result={...result,...recommendations};
  }
  output({result:result||{}});
 }catch(e){output({error:e.message});}
}
