import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

const workflow=readFileSync('.github/workflows/release.yml','utf8');
const publish=workflow.split('      - name: Publish checksums and archives')[1].split('        run: |\n')[1].replace(/^          /gm,'');
for(const [tag,prerelease] of [['v4.0.1',false],['v4.1.0-rc.1',true],['v4.1.0+build-1',false]]) {
 for(const exists of [false,true]) test(`release classification ${tag}, existing=${exists}`,()=>{
  const dir=mkdtempSync(join(tmpdir(),'easy-proxies-release-'));
  try {
   const bin=join(dir,'bin'),dist=join(dir,'dist'),notes=join(dir,'docs','releases'),calls=join(dir,'calls');
   mkdirSync(bin);mkdirSync(dist);mkdirSync(notes,{recursive:true});
   writeFileSync(join(dist,'easy_proxies_fixture.tar.gz'),'archive');
   writeFileSync(join(notes,tag+'.md'),'release notes');
   writeFileSync(join(bin,'gh'),'#!/bin/sh\nprintf "%s\\n" "$*" >> "$FIXTURE_CALLS"\nif [ "$2" = view ]; then [ "$FIXTURE_EXISTS" = true ]; else exit 0; fi\n',{mode:0o755});
   writeFileSync(join(bin,'sha256sum'),'#!/bin/sh\nprintf "%s  %s\\n" fixture "$1"\n',{mode:0o755});
   const result=spawnSync('bash',['-e','-c',publish],{cwd:dir,encoding:'utf8',env:{...process.env,PATH:bin+':'+process.env.PATH,TAG:tag,REPO:'fixture/repository',FIXTURE_EXISTS:String(exists),FIXTURE_CALLS:calls}});
   assert.equal(result.status,0,result.stderr);
   const lines=readFileSync(calls,'utf8').trim().split('\n');
   assert.ok(lines.every(line=>line.includes('--repo fixture/repository')));
   if(!exists) {
    const create=lines.find(line=>line.startsWith('release create '));
    assert.ok(create.includes('--verify-tag'));assert.ok(create.includes('--notes-file ../docs/releases/'+tag+'.md'));
    assert.equal(create.includes('--prerelease'),prerelease);assert.equal(create.includes('--latest=false'),prerelease);
   } else {
    assert.equal(lines.some(line=>line.startsWith('release create ')),false);
    assert.equal(lines.some(line=>line.startsWith('release edit ') && line.includes('--prerelease --latest=false')),prerelease);
   }
   assert.ok(lines.at(-1).startsWith('release upload '));
  } finally {rmSync(dir,{recursive:true,force:true});}
 });
}
