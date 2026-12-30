// Used by registerHooks (synchronous) and module.register (asynchronous).
import {readFileSync} from 'node:fs';

const host = new URL('../js_host.mjs', import.meta.url).href;
const bundled = new Map([
  ['axios', './axios.mjs'],
  ['cheerio', './cheerio.mjs'],
  ['@catpaw/pan', './pan.mjs'],
  ['@catpaw/pans', './pans.mjs'],
  ['@catpaw/quark', './quark.mjs'],
  ['acorn', './acorn.mjs'],
  ['tough-cookie', './tough-cookie.mjs']
]);

export function resolve(specifier, context, nextResolve) {
  // Standalone .js sources can be outside a package or in a CommonJS project.
  // Only override the entry point, leaving its dependencies to Node.
  if (context.parentURL === host && specifier.startsWith('file:') && specifier.endsWith('.js')) {
    const source = readFileSync(new URL(specifier), 'utf8');
    if (/^\s*(?:import\s+(?!\()|export\s+)/m.test(source)) {
      return {url: specifier, format: 'module', shortCircuit: true};
    }
  }
  const fallback = bundled.get(specifier);
  if (!fallback || !context.parentURL?.startsWith('file:')) return nextResolve(specifier, context);

  // Resolve with the source's own ESM conditions first, including import-only packages.
  function onMissing(error) {
    if (error.code !== 'ERR_MODULE_NOT_FOUND') throw error;
    return {url: new URL(fallback, import.meta.url).href, shortCircuit: true};
  }
  try {
    const result = nextResolve(specifier, context);
    return result.then ? result.catch(onMissing) : result;
  } catch (error) {
    return onMissing(error);
  }
}
