// Fails when src/api/schema.d.ts differs from what openapi-typescript
// generates from ../../shared/audiocore/api/neptone.yaml today (CI drift check).
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const dir = mkdtempSync(join(tmpdir(), 'neptone-api-'));
try {
  const out = join(dir, 'schema.d.ts');
  execFileSync(process.execPath, ['node_modules/openapi-typescript/bin/cli.js', '../../shared/audiocore/api/neptone.yaml', '-o', out], { stdio: 'pipe' });
  if (readFileSync(out, 'utf8') !== readFileSync('src/api/schema.d.ts', 'utf8')) {
    console.error('src/api/schema.d.ts is stale: run `npm run gen:api` in webApp/client/ and commit the result.');
    process.exit(1);
  }
  console.log('src/api/schema.d.ts matches shared/audiocore/api/neptone.yaml');
} finally {
  rmSync(dir, { recursive: true, force: true });
}
