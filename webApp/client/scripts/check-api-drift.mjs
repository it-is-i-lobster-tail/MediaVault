// Fails when a generated type file under src/api differs from what
// openapi-typescript makes from its API spec today (the CI drift check).
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const specs = {
  audio: '../../shared/audiocore/api/neptone.yaml',
  video: '../../video/api/cuemarkd.yaml',
  core: '../../core/api/core.yaml',
};

const dir = mkdtempSync(join(tmpdir(), 'mediavault-api-'));
let stale = false;
try {
  for (const [name, spec] of Object.entries(specs)) {
    const out = join(dir, `${name}.d.ts`);
    execFileSync(process.execPath, ['node_modules/openapi-typescript/bin/cli.js', spec, '-o', out], { stdio: 'pipe' });
    if (readFileSync(out, 'utf8') !== readFileSync(`src/api/${name}.d.ts`, 'utf8')) {
      console.error(`src/api/${name}.d.ts is stale: run \`npm run gen:api\` in webApp/client/ and commit the result.`);
      stale = true;
    }
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}
if (stale) process.exit(1);
console.log('The generated API types match the specs.');
