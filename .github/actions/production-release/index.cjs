// The runner supplies Actions artifact credentials to JavaScript actions.
// Child signing hooks inherit that scoped runtime; shell steps do not receive it.
const { spawnSync } = require('node:child_process');

for (const [command, args] of [
  ['goreleaser', ['release', '--config', '.goreleaser.yaml', '--clean', '--fail-fast', '--timeout=5h', '--skip=checksum,sign,publish,docker']],
  ['go', ['run', './cmd/release', 'stage', 'dist']],
]) {
  const result = spawnSync(command, args, { stdio: 'inherit', env: process.env });
  if (result.error || result.status !== 0) {
    console.error(`${command} failed; release stopped without an unsigned fallback`);
    process.exit(result.status || 1);
  }
}
