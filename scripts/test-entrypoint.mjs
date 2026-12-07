import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, existsSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

// The fake binary reports a version for --version and otherwise records the
// arguments plus which binary the entrypoint actually started.
const FAKE_BINARY = `#!/bin/sh
if [ "$1" = "--version" ] || [ "$1" = "-version" ]; then
  if [ "$0" = "$FIXTURE_CANDIDATE" ]; then
    [ -n "$FIXTURE_CANDIDATE_BROKEN" ] && exit 1
    echo "easy_proxies \${FIXTURE_CANDIDATE_VERSION:-v9.9.9}"
  else
    echo "easy_proxies \${FIXTURE_VERSION:-v1.0.0}"
  fi
  exit 0
fi
printf "%s\\n" "$@" > "$FIXTURE_ARGS"
printf "%s\\n" "$0" > "$FIXTURE_BINARY"
`;

function fixture(run) {
  const dir=mkdtempSync(join(tmpdir(),'easy-proxies-entrypoint-'));
  try {
    const configDir=join(dir,'config'); mkdirSync(configDir);
    const binary=join(dir,'fake-proxy'); const argsFile=join(dir,'args'); const binaryFile=join(dir,'started');
    writeFileSync(binary,FAKE_BINARY,{mode:0o755});
    const candidate=join(configDir,'bin','easy_proxies');
    const example=join(dir,'example.yaml'); writeFileSync(example,'nodes_file: nodes.txt\n');
    const env={...process.env,EASY_PROXIES_CONFIG_DIR:configDir,EASY_PROXIES_EXAMPLE_CONFIG:example,EASY_PROXIES_BINARY:binary,FIXTURE_ARGS:argsFile,FIXTURE_BINARY:binaryFile,FIXTURE_CANDIDATE:candidate};
    const installCandidate=()=>{mkdirSync(join(configDir,'bin'),{recursive:true});writeFileSync(candidate,FAKE_BINARY,{mode:0o755});return candidate;};
    run({dir,configDir,example,argsFile,binary,binaryFile,candidate,env,installCandidate,exec:(args=[])=>spawnSync('sh',['entrypoint.sh',...args],{env,encoding:'utf8'})});
  } finally { rmSync(dir,{recursive:true,force:true}); }
}
test('entrypoint creates private defaults and execs selected config',()=>fixture(f=>{
  const r=f.exec(); assert.equal(r.status,0,r.stderr); assert.equal(readFileSync(f.argsFile,'utf8'),`--config\n${f.configDir}/config.yaml\n`);
  assert.ok(existsSync(join(f.configDir,'nodes.txt'))); assert.equal(statSync(join(f.configDir,'config.yaml')).mode & 0o777,0o600);
}));
for(const form of ['--config','-config','--config=','-config=']) test(`custom config bypasses unrelated mounts (${form})`,()=>fixture(f=>{
  mkdirSync(join(f.configDir,'config.yaml')); const custom=join(f.dir,'custom.yaml'); writeFileSync(custom,'fixture: true\n');
  const args=form.endsWith('=') ? [form+custom] : [form,custom]; const r=f.exec(args);
  assert.equal(r.status,0,r.stderr); assert.equal(readFileSync(f.argsFile,'utf8'),args.join('\n')+'\n'); assert.ok(!existsSync(join(f.configDir,'nodes.txt')));
}));
test('directory bind mount fails with actionable error',()=>fixture(f=>{ mkdirSync(join(f.configDir,'config.yaml')); const r=f.exec(); assert.equal(r.status,1); assert.match(r.stderr,/directory, not a file/); assert.ok(!existsSync(f.argsFile)); }));
test('failed config copy never starts proxy',()=>fixture(f=>{ f.env.EASY_PROXIES_EXAMPLE_CONFIG=join(f.dir,'missing'); const r=f.exec(); assert.equal(r.status,1); assert.match(r.stderr,/Failed to create/); assert.ok(!existsSync(f.argsFile)); }));
test('directory nodes mount fails before exec',()=>fixture(f=>{ mkdirSync(join(f.configDir,'nodes.txt')); const r=f.exec(); assert.equal(r.status,1); assert.match(r.stderr,/nodes.txt is a directory/); assert.ok(!existsSync(f.argsFile)); }));
test('missing or empty --config value fails',()=>fixture(f=>{ for(const args of [['--config'],['--config='],['--config',join(f.dir,'missing')]]) { const r=f.exec(args); assert.equal(r.status,1); assert.ok(!existsSync(f.argsFile)); } }));
test('help does not require valid mounts',()=>fixture(f=>{ mkdirSync(join(f.configDir,'config.yaml')); assert.equal(f.exec(['--help']).status,0); }));
test('version does not require valid mounts',()=>fixture(f=>{
  mkdirSync(join(f.configDir,'config.yaml'));
  const r=f.exec(['--version']); assert.equal(r.status,0,r.stderr); assert.match(r.stdout,/^easy_proxies v1\.0\.0/);
  assert.ok(!existsSync(f.argsFile)); assert.ok(!existsSync(join(f.configDir,'nodes.txt')));
}));
test('newer candidate binary in the config volume wins',()=>fixture(f=>{
  f.env.FIXTURE_VERSION='v3.3.0'; f.env.FIXTURE_CANDIDATE_VERSION='v3.4.0'; const candidate=f.installCandidate();
  const r=f.exec(); assert.equal(r.status,0,r.stderr);
  assert.equal(readFileSync(f.binaryFile,'utf8').trim(),candidate); assert.match(r.stderr,/Using updated binary v3\.4\.0/);
  assert.equal(readFileSync(f.argsFile,'utf8'),`--config\n${f.configDir}/config.yaml\n`);
}));
test('older or equal candidate keeps the image binary',()=>fixture(f=>{
  for(const version of ['v3.2.9','v3.3.0']) {
    f.env.FIXTURE_VERSION='v3.3.0'; f.env.FIXTURE_CANDIDATE_VERSION=version; f.installCandidate();
    const r=f.exec(); assert.equal(r.status,0,r.stderr);
    assert.equal(readFileSync(f.binaryFile,'utf8').trim(),f.binary); assert.doesNotMatch(r.stderr,/Using updated binary/);
  }
}));
test('broken candidate is ignored',()=>fixture(f=>{
  f.env.FIXTURE_VERSION='v3.3.0'; f.env.FIXTURE_CANDIDATE_BROKEN='1'; f.installCandidate();
  const r=f.exec(); assert.equal(r.status,0,r.stderr);
  assert.equal(readFileSync(f.binaryFile,'utf8').trim(),f.binary); assert.match(r.stderr,/Ignoring .*does not run/);
}));
test('candidate next to a custom config is selected',()=>fixture(f=>{
  const custom=join(f.dir,'custom.yaml'); writeFileSync(custom,'fixture: true\n');
  const candidate=join(f.dir,'bin','easy_proxies'); mkdirSync(join(f.dir,'bin'),{recursive:true}); writeFileSync(candidate,FAKE_BINARY,{mode:0o755});
  f.env.FIXTURE_CANDIDATE=candidate; f.env.FIXTURE_VERSION='v3.3.0'; f.env.FIXTURE_CANDIDATE_VERSION='v3.4.0';
  const r=f.exec(['--config',custom]); assert.equal(r.status,0,r.stderr);
  assert.equal(readFileSync(f.binaryFile,'utf8').trim(),candidate);
}));
