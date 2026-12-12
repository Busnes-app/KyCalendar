import { createHash } from 'node:crypto';
import { readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import type { Plugin } from 'vite';

export function hostedSRI(): Plugin {
  return {
    name: 'ky-sri',
    apply: 'build',
    writeBundle({ dir }, bundle) {
      if (!dir) throw new Error('Expected a hosted output directory');
      const chunks = Object.values(bundle).filter(entry => entry.type === 'chunk');
      if (chunks.length !== 1 || !chunks[0].isEntry) throw new Error('Expected one hosted entry script');
      rmSync(join(dir, 'sw.js'), { force: true });
      const index = join(dir, 'index.html');
      let scripts = 0;
      const html = readFileSync(index, 'utf8').replace(/<script\b[^>]*>|<link\b[^>]*>/gi, tag => {
        const script = tag.startsWith('<script');
        if (/\brel="modulepreload"/i.test(tag)) throw new Error('Unexpected hosted preload');
        if (!script && !/\brel="stylesheet"/i.test(tag)) return tag;
        const file = (script ? /\ssrc="\/(assets\/[^"]+)"/ : /\shref="\/(assets\/[^"]+)"/).exec(tag)?.[1];
        if (!file || !(file in bundle) || /\sintegrity=/i.test(tag)) throw new Error('Expected a local build asset');
        if (script) scripts++;
        const digest = createHash('sha384').update(readFileSync(join(dir, file))).digest('base64');
        return tag.replace(/\s+crossorigin(?:="[^"]*")?/gi, '').replace(/>$/, ` integrity="sha384-${digest}" crossorigin="anonymous">`);
      });
      if (scripts !== 1) throw new Error('Expected one hosted entry script in HTML');
      writeFileSync(index, html);
    },
  };
}
