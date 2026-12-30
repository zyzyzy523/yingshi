import modules from './vendor/catpaw.cjs';
import {getCache} from './pans.mjs';
import {server} from './server.mjs';

// CatPaw initializes the provider list in the host before loading a site.
globalThis.Pans = await getCache(server);
globalThis.getPanName = key => globalThis.Pans.find(pan => pan.key === key)?.name;
globalThis.getPanEnabled = key => globalThis.Pans.find(pan => pan.key === key)?.enable;
globalThis.YidongAuthorization = String(server.config.yidong?.authorization || '').replace(/^Basic\s+/i, '').trim();
globalThis.messageToDart ??= async () => null;

export const {ua, init, detail, proxy, play, getPanInfos, deduplicateShareUrls} = modules['@catpaw/pan'];
