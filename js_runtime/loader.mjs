// Used by registerHooks (synchronous) and module.register (asynchronous).
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';

const host = new URL('../js_host.mjs', import.meta.url).href;
const axios = new URL('./axios.mjs', import.meta.url).href;

export function resolve(specifier, context, nextResolve) {
  // Standalone .js sources can be outside a package or in a CommonJS project.
  // Only override the entry point, leaving its dependencies to Node.
  if (context.parentURL === host && specifier.startsWith('file:') && specifier.endsWith('.js')) {
    const source = readFileSync(new URL(specifier), 'utf8');
    if (/^\s*(?:import\s+(?!\()|export\s+)/m.test(source)) {
      return {url: specifier, format: 'module', shortCircuit: true};
    }
  }
  if (specifier === 'axios' && context.parentURL?.startsWith('file:')) {
    try {
      createRequire(context.parentURL).resolve(specifier);
    } catch (error) {
      if (error.code === 'MODULE_NOT_FOUND') {
        return {url: axios, shortCircuit: true};
      }
    }
  }
  return nextResolve(specifier, context);
}
