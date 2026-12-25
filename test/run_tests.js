'use strict';
var cp = require('child_process');
var path = require('path');

var tests = ['test_client.js', 'test_app.js', 'test_i18n.js'];
for (var i = 0; i < tests.length; i++) {
    console.log('=== Running ' + tests[i] + ' ===');
    cp.execFileSync(process.execPath, [path.join(__dirname, tests[i])], { stdio: 'inherit' });
}
console.log('All JS tests passed.');
