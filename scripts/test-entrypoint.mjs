import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, existsSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

const FAKE_BINARY = `#!/bin/sh
if [ "$1" = "--compare-versions" ] || [ "$1" = "-compare-versions" ]; then
  [ "$0" = "$FIXTURE_CANDIDATE" ] && exit 2
  printf "%s\\n" "$@" > "$FIXTURE_COMPARE_ARGS"
  printf "%s\\n" "$0" > "$FIXTURE_COMPARE_BINARY"
  if [ -n "$FIXTURE_COMPARATOR_BINARY" ]; then
    exec "$FIXTURE_COMPARATOR_BINARY" "$@"
  fi
  echo "\${FIXTURE_COMPARISON-1}"
  exit "\${FIXTURE_COMPARE_STATUS:-0}"
fi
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
    const compareArgsFile=join(dir,'compare-args'); const compareBinaryFile=join(dir,'compared');
    const env={...process.env,EASY_PROXIES_CONFIG_DIR:configDir,EASY_PROXIES_EXAMPLE_CONFIG:example,EASY_PROXIES_BINARY:binary,FIXTURE_ARGS:argsFile,FIXTURE_BINARY:binaryFile,FIXTURE_CANDIDATE:candidate,FIXTURE_COMPARE_ARGS:compareArgsFile,FIXTURE_COMPARE_BINARY:compareBinaryFile,FIXTURE_COMPARATOR_BINARY:'',FIXTURE_COMPARISON:'1',FIXTURE_COMPARE_STATUS:'0',FIXTURE_VERSION:'v1.0.0',FIXTURE_CANDIDATE_VERSION:'v9.9.9',FIXTURE_CANDIDATE_BROKEN:''};
    const installCandidate=()=>{mkdirSync(join(configDir,'bin'),{recursive:true});writeFileSync(candidate,FAKE_BINARY,{mode:0o755});return candidate;};
    run({dir,configDir,example,argsFile,binary,binaryFile,compareArgsFile,compareBinaryFile,candidate,env,installCandidate,exec:(args=[])=>spawnSync('sh',[join(process.cwd(),'entrypoint.sh'),...args],{env,encoding:'utf8'})});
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
test('help does not require valid mounts',()=>fixture(f=>{
  mkdirSync(join(f.configDir,'config.yaml')); assert.equal(f.exec(['--help']).status,0);
  assert.ok(!existsSync(join(f.configDir,'nodes.txt'))); assert.ok(!existsSync(f.compareArgsFile));
}));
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
  assert.equal(readFileSync(f.compareArgsFile,'utf8'),'--compare-versions\nv3.4.0\nv3.3.0\n');
  assert.equal(readFileSync(f.compareBinaryFile,'utf8').trim(),f.binary);
}));
test('older or equal candidate keeps the image binary',()=>fixture(f=>{
  for(const version of ['v3.2.9','v3.3.0']) {
    f.env.FIXTURE_VERSION='v3.3.0'; f.env.FIXTURE_CANDIDATE_VERSION=version; f.env.FIXTURE_COMPARISON=version==='v3.3.0'?'0':'-1'; f.installCandidate();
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
for(const form of ['--compare-versions=false','-compare-versions=false']) test(`disabled comparator preserves normal config preparation (${form})`,()=>fixture(f=>{
  const r=f.exec([form]); assert.equal(r.status,0,r.stderr);
  assert.ok(existsSync(join(f.configDir,'config.yaml'))); assert.ok(existsSync(join(f.configDir,'nodes.txt')));
  assert.equal(readFileSync(f.binaryFile,'utf8').trim(),f.binary); assert.ok(!existsSync(f.compareArgsFile));
}));
for(const [output,status] of [['1','2'],['','0'],['unexpected','0'],['1\n0','0'],['-1','0'],['0','0']]) test(`comparison failure or non-newer output keeps image (${JSON.stringify(output)}, ${status})`,()=>fixture(f=>{
  f.installCandidate(); f.env.FIXTURE_COMPARISON=output; f.env.FIXTURE_COMPARE_STATUS=status;
  const r=f.exec(); assert.equal(r.status,0,r.stderr);
  assert.equal(readFileSync(f.binaryFile,'utf8').trim(),f.binary); assert.doesNotMatch(r.stderr,/Using updated binary/);
}));
test('Go comparison CLI and entrypoint agree on semantic versions without config startup',()=>fixture(f=>{
  const comparator=join(f.dir,'compare-proxy');
  const build=spawnSync('go',['build','-o',comparator,'./cmd/easy_proxies'],{encoding:'utf8'});
  assert.equal(build.status,0,build.stderr);
  const compare=(args)=>spawnSync(comparator,args,{cwd:f.configDir,encoding:'utf8'});
  const cases=[
    ['v3.4.0','v3.4.0-rc.1',1],
    ['v3.4.0-rc.1','v3.4.0',-1],
    ['v3.4.0-rc.10','v3.4.0-rc.2',1],
    ['v3.4.0-rc.2','v3.4.0-rc.10',-1],
    ['v3.4.0+build.2','v3.4.0+build.1',0],
    ['v3.4.0-rc.2+build.2','v3.4.0-rc.2+build.1',0],
    ['V3.4','v3.4.0',0],
    ['v4','v3.4.0',1],
    ['v3.3.9','v3.4.0',-1],
    ['dev','v3.4.0',null],
    ['v3.4.0','dev',null],
    ['dev','dev',null],
    ['latest','v3.4.0',null],
    ['v3.4.0','v3.4.0-',null],
    ['v3.4.0-','v3.4.0',null],
    ['v3.4.0-rc.01','v3.4.0-rc.1',null],
    ['v03.4.0','v3.4.0',null],
    ['v3.4.0+bad..build','v3.4.0',null],
    ['vV3.4.0','v3.4.0',null],
  ];
  for(const [candidate,base,order] of cases) {
    const r=compare(['--compare-versions',candidate,base]);
    assert.equal(r.status,order===null?2:0,`${candidate}, ${base}: ${r.stderr}`);
    assert.equal(r.stdout,order===null?'':`${order}\n`);
    if(order===null) assert.match(r.stderr,/valid semantic versions/); else assert.equal(r.stderr,'');
  }
  for(const args of [[],['v1'],['v1','v2','v3'],['','v1'],['v1','']]) {
    const r=compare(['--compare-versions',...args]); assert.equal(r.status,2,r.stderr);
    assert.equal(r.stdout,''); assert.ok(r.stderr.length>0);
  }
  const withConfig=compare(['--config',join(f.dir,'missing.yaml'),'--compare-versions','v2','v1']);
  assert.equal(withConfig.status,0,withConfig.stderr); assert.equal(withConfig.stdout,'1\n');
  for(const args of [['--version'],['--help']]) {
    const r=compare(args); assert.equal(r.status,0,r.stderr);
  }
  assert.ok(!existsSync(join(f.configDir,'config.yaml'))); assert.ok(!existsSync(join(f.configDir,'nodes.txt')));

  f.env.FIXTURE_COMPARATOR_BINARY=comparator; f.installCandidate();
  for(const [candidate,base,order] of cases) {
    f.env.FIXTURE_CANDIDATE_VERSION=candidate; f.env.FIXTURE_VERSION=base;
    const r=f.exec(); assert.equal(r.status,0,`${candidate}, ${base}: ${r.stderr}`);
    assert.equal(readFileSync(f.binaryFile,'utf8').trim(),order===1?f.candidate:f.binary,`${candidate}, ${base}`);
    assert.equal(readFileSync(f.compareBinaryFile,'utf8').trim(),f.binary);
    assert.equal(readFileSync(f.compareArgsFile,'utf8'),`--compare-versions\n${candidate}\n${base}\n`);
  }
  for(const form of ['--compare-versions','-compare-versions','--compare-versions=true','-compare-versions=true']) {
    const configDir=join(f.dir,form); mkdirSync(configDir);
    const env={...f.env,EASY_PROXIES_BINARY:comparator,EASY_PROXIES_CONFIG_DIR:configDir};
    for(const [args,status] of [[[form,'v3.4.0','v3.4.0-rc.1'],0],[[form],2],[[form,'dev','v3.4.0'],2]]) {
      const r=spawnSync('sh',[join(process.cwd(),'entrypoint.sh'),...args],{env,encoding:'utf8'});
      assert.equal(r.status,status,r.stderr); assert.equal(r.stdout,status===0?'1\n':'');
      assert.ok(!existsSync(join(configDir,'config.yaml'))); assert.ok(!existsSync(join(configDir,'nodes.txt')));
    }
  }
}));
