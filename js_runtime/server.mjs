// Each source runs in its own process. CatPaw reads site and provider settings
// through both server.config and a mutable, slash-delimited JSON store.
export const server = {};

export function configureServer(ext) {
  server.config = ext && typeof ext === 'object' ? ext : {};
  const data = structuredClone(server.config);
  const parts = path => path.split('/').filter(Boolean);
  function read(keys) {
    let current = data;
    for (const key of keys) {
      if (current == null || !Object.hasOwn(current, key)) return undefined;
      current = current[key];
    }
    return current;
  }
  function set(target, key, value) {
    // Treat keys such as __proto__ as ordinary JSON data.
    Object.defineProperty(target, key, {value, enumerable: true, configurable: true, writable: true});
  }
  server.db = {
    async getObjectDefault(path, fallback) { return read(parts(path)) ?? fallback; },
    async getData(path) {
      const value = read(parts(path));
      if (value === undefined) throw Error('缺少配置 ' + path);
      return value;
    },
    async push(path, value) {
      const keys = parts(path);
      const last = keys.pop();
      if (last === undefined) throw Error('不支持覆盖全部配置');
      let target = data;
      for (const key of keys) {
        if (!Object.hasOwn(target, key)) set(target, key, {});
        target = target[key];
      }
      set(target, last, value);
    },
    async delete(path) {
      const keys = parts(path);
      const key = keys.pop();
      const parent = read(keys);
      if (key !== undefined && parent) delete parent[key];
    }
  };
}
