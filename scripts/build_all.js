#!/usr/bin/env node
'use strict';
/**
 * build_all.js - Syncs the client library, builds the static Linux Go tool artifact
 * (dist/mgu-localsend@<ver>.tgz), and builds the iDrive 7 OAP app package
 * (dist/localsend@<ver>.tgz).
 */
var fs = require('fs');
var path = require('path');
var cp = require('child_process');

var ROOT = path.resolve(__dirname, '..');

// Keep app's bundled client library identical to client/mgu_localsend_client.js.
var clientSrc = path.join(ROOT, 'client', 'mgu_localsend_client.js');
var clientDst = path.join(ROOT, 'apps', 'localsend', 'mgu_localsend_client.js');
fs.copyFileSync(clientSrc, clientDst);

// 1. Build & pack tool artifact (static linux/amd64 Go binary + systemd units).
cp.execFileSync(process.execPath, [path.join(ROOT, 'scripts', 'pack_tool.js')], { cwd: ROOT, stdio: 'inherit' });

// 2. Build iDrive 7 OAP app package (omitting non-redistributable oap-sdk).
var buildPy = path.join(ROOT, 'vendor', 'cauliflowermossgrape-idrive7-apps', 'kit', 'tools', 'build.py');
cp.execFileSync('python3', [buildPy, '--omit-sdk', 'localsend'], { cwd: ROOT, stdio: 'inherit' });

console.log('Build complete: dist/mgu-localsend@*.tgz and dist/localsend@*.tgz ready.');
