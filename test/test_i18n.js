'use strict';
/**
 * test_i18n.js - Localization completeness, language resolution priority,
 * live RHMI StringBundle switching, HmiText UTF-8 safety / slot budget,
 * End-User-First Chinese copy audit, and ES2017 syntax verification.
 */
var assert = require('assert');
var EventEmitter = require('events');
var fs = require('fs');
var os = require('os');
var path = require('path');

var ROOT = path.resolve(__dirname, '..');
var APP_DIR = path.join(ROOT, 'apps', 'localsend');
var KIT_DIR = path.resolve(process.env.MGU_KIT_DIR || path.join(ROOT, 'vendor', 'mgu-kit'));

var i18n = require(path.join(APP_DIR, 'i18n'));
var helpers = require(path.join(APP_DIR, 'lib', 'ui_helpers'));
var LocalSendUIController = require(path.join(APP_DIR, 'ui_controller')).LocalSendUIController;
var mkdirpSync = require(path.join(APP_DIR, 'local_files')).mkdirpSync;
var HmiText = require(path.join(KIT_DIR, 'runtime', 'hmi_text')).HmiText;
var checkEs2017 = require(path.join(KIT_DIR, 'tools', 'check_es2017'));

function rmrfSync(target) {
    if (!target || !fs.existsSync(target)) return;
    var st = fs.lstatSync(target);
    if (st.isDirectory() && !st.isSymbolicLink()) {
        var entries = fs.readdirSync(target);
        for (var i = 0; i < entries.length; i++) rmrfSync(path.join(target, entries[i]));
        fs.rmdirSync(target);
    } else {
        fs.unlinkSync(target);
    }
}

function collectJsFiles(dir, out) {
    out = out || [];
    var entries = fs.readdirSync(dir);
    for (var i = 0; i < entries.length; i++) {
        var full = path.join(dir, entries[i]);
        var st = fs.statSync(full);
        if (st.isDirectory()) collectJsFiles(full, out);
        else if (entries[i].slice(-3) === '.js') out.push(full);
    }
    return out;
}

function createFakeRhmiFromSpec(uiDesc, baseSids) {
    var stringBundleData = Object.assign({}, baseSids);
    var bundleSetCalls = [];
    var rawTextWrites = [];
    var toolbarTextWrites = [];
    var handlers = {};
    var visHandlers = [];
    var vis = {};
    var openScreens = { MAIN: true };
    var compsByName = {};

    var stringBundle = {
        setStrings: function (patch) {
            bundleSetCalls.push(Object.assign({}, patch));
            Object.assign(stringBundleData, patch);
            return Promise.resolve();
        }
    };

    var containers = uiDesc.containers || {};
    Object.keys(containers).forEach(function (cid) {
        var cont = containers[cid];
        var contObj = {
            _name: cont.name,
            _uiDescription: cont,
            getStringBundle: function () { return stringBundle; },
            on: function () {}
        };
        compsByName[cont.name] = contObj;

        var comps = cont.components || {};
        Object.keys(comps).forEach(function (compId) {
            var desc = comps[compId];
            var cellValues = {};
            compsByName[desc.name] = {
                _name: desc.name,
                _uiDescription: desc,
                _cellValues: cellValues,
                getStringBundle: function () { return stringBundle; },
                setValue: function () {
                    var cell, val, type;
                    if (arguments.length === 3) {
                        cell = arguments[0];
                        val = arguments[1];
                        type = arguments[2];
                        cellValues[cell] = { val: val, type: type };
                        if (cell === 'ToolbarText') {
                            toolbarTextWrites.push({ comp: desc.name, val: val, type: type, resolved: stringBundleData[val] });
                        }
                    } else {
                        cell = arguments[1];
                        val = arguments[2];
                        type = arguments[3];
                        cellValues[arguments[0] + ':' + cell] = { val: val, type: type };
                    }
                    if (type === 'Text') {
                        rawTextWrites.push({ comp: desc.name, cell: cell, val: String(val) });
                    }
                    return Promise.resolve();
                },
                setProperty: function () { return Promise.resolve(); },
                on: function () {}
            };
        });
    });

    var hmiText = new HmiText();
    var ui = {
        _hmiText: hmiText,
        _stringBundleData: stringBundleData,
        _bundleSetCalls: bundleSetCalls,
        _rawTextWrites: rawTextWrites,
        _toolbarTextWrites: toolbarTextWrites,
        _compsByName: compsByName,
        handlers: handlers,
        vis: vis,
        comp: function (name) { return compsByName[name] || null; },
        _try: function (_what, p) { return Promise.resolve(p); },
        text: function (name, val) {
            var c = compsByName[name];
            return c ? hmiText.set(c, name, 0, 'Text', val) : Promise.resolve();
        },
        cells: function (name, row, obj) {
            var c = compsByName[name];
            if (!c) return Promise.resolve();
            return Promise.all(Object.keys(obj).map(function (k) {
                return hmiText.set(c, name, row, k, obj[k]);
            }));
        },
        visible: function (name, on) { vis[name] = !!on; return Promise.resolve(); },
        toolbarIcon: function () { return Promise.resolve(); },
        onClick: function (name, fn) { handlers[name] = fn; },
        onVisible: function (fn) { visHandlers.push(fn); },
        open: function (name) {
            openScreens[name] = true;
            visHandlers.forEach(function (fn) { fn(name, true); });
            return Promise.resolve();
        },
        close: function (name) {
            openScreens[name] = false;
            visHandlers.forEach(function (fn) { fn(name, false); });
            return Promise.resolve();
        },
        isVisible: function (name) { return !!openScreens[name]; },
        click: function (name) {
            if (!handlers[name]) throw new Error('no click handler for ' + name);
            return Promise.resolve(handlers[name]({}));
        },
        resolvedCell: function (compName, cell, row) {
            var c = compsByName[compName];
            if (!c) return '';
            var key = (row === null || row === undefined) ? cell : (row + ':' + cell);
            var entry = c._cellValues[key];
            if (!entry) return '';
            if (entry.type === 'StringId') return stringBundleData[entry.val] || '';
            return String(entry.val);
        }
    };
    return ui;
}

class StubClient extends EventEmitter {
    constructor() {
        super();
        this.state = {
            apiVersion: 1,
            version: '0.3.0',
            protocolVersion: '2.2',
            alias: 'Happy Apple',
            active: true,
            discovering: true,
            receiving: false,
            draining: false,
            receiveOwner: 'none',
            busy: false,
            remainingSec: 0,
            autoAcceptTrusted: false,
            debugLog: false,
            peers: [
                { id: 'P1', alias: 'iPhone 16', deviceModel: 'iPhone', deviceType: 'mobile', protocol: 'https', trusted: true },
                { id: 'P2', alias: 'MacBook Pro', deviceModel: 'macOS', deviceType: 'desktop', protocol: 'http', trusted: false },
                { id: 'P3', alias: '张明的手机', deviceType: 'mobile', protocol: 'https', trusted: false },
                { id: 'P4', alias: 'iPad Air', deviceModel: 'iPad', deviceType: 'mobile', protocol: 'https', trusted: true },
                { id: 'P5', alias: '工作电脑', deviceType: 'desktop', protocol: 'https', trusted: false }
            ],
            trusted: [
                { fingerprint: 'F1', alias: 'iPhone 16', deviceModel: 'iPhone' },
                { fingerprint: 'F2', alias: '张明的手机', deviceModel: 'Android' },
                { fingerprint: 'F3', alias: 'MacBook Pro', deviceModel: 'macOS' },
                { fingerprint: 'F4', alias: 'iPad Air', deviceModel: 'iPad' },
                { fingerprint: 'F5', alias: '家用电脑', deviceModel: 'Windows' },
                { fingerprint: 'F6', alias: '备用机', deviceModel: 'iPhone' }
            ]
        };
    }
    startDiscovery() { return Promise.resolve({ ok: true, state: this.state }); }
    stopDiscovery() { return Promise.resolve({ ok: true, state: this.state }); }
    startReceive() { return Promise.resolve({ ok: true, state: this.state }); }
    stopReceive() { return Promise.resolve({ ok: true, state: this.state }); }
    refreshPeers() { return Promise.resolve({ ok: true, state: this.state }); }
    respondIncoming() { return Promise.resolve({ ok: true, state: this.state }); }
    cancelTransfer() { return Promise.resolve({ ok: true, state: this.state }); }
    sendFile() { return Promise.resolve({ ok: true, state: this.state }); }
    newRandomName() { return Promise.resolve({ ok: true, state: this.state }); }
    setAutoAccept() { return Promise.resolve({ ok: true, state: this.state }); }
    forgetTrusted() { return Promise.resolve({ ok: true, state: this.state }); }
    debugStatus() {
        return Promise.resolve({
            ok: true,
            debug: {
                sharingActive: true,
                debugLog: false,
                localIp: '172.16.222.100',
                port: 53317,
                peerCount: 5,
                discoveryLeaseCount: 1,
                receiveLease: { ownerApp: 'localsend', appName: 'LocalSend', state: 'idle', remainingSec: 180 },
                activeTransfer: { ownerApp: 'localsend', direction: 'out', filesDone: 1, filesTotal: 2, percent: 50 },
                connectedClients: [{ appId: 'localsend', ownsReceive: true, discoveryLeases: 1 }]
            }
        });
    }
    debugForceReset() { return Promise.resolve({ ok: true, debug: { sharingActive: false, connectedClients: [] } }); }
    setDebugLog(on) { this.state.debugLog = !!on; return Promise.resolve({ ok: true, debug: { debugLog: !!on } }); }
    getDebugLog() { return Promise.resolve({ ok: true, logText: 'sample log\n' }); }
}

async function run() {
    var passed = 0;
    function ok(name) {
        passed += 1;
        console.log('  PASS:', name);
    }

    // 1. i18n language parsing & resolution priority
    assert.strictEqual(i18n.parseHmiLanguage(11).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage(26).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage(10).appLang, 'en');
    assert.strictEqual(i18n.parseHmiLanguage(2).appLang, 'en');
    assert.strictEqual(i18n.parseHmiLanguage(0).valid, false);
    assert.strictEqual(i18n.parseHmiLanguage(255).valid, false);
    assert.strictEqual(i18n.parseHmiLanguage('CHINESISCH_SIMPLE').appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage('KANTONESISCH_SIMPLE').appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage({ name: 'CHINESISCH_SIMPLE' }).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage({ value: 11 }).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage('zh_CN').appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage('zh_yue_Hans_CN').appLang, 'zh-CN');
    assert.strictEqual(i18n.parseHmiLanguage('zh_TW').appLang, 'en');
    assert.strictEqual(i18n.parseHmiLanguage('en_US').appLang, 'en');
    assert.strictEqual(i18n.parseHmiLanguage('KEINE_SPRACHE').valid, false);
    assert.strictEqual(i18n.parseHmiLanguage('SIGNAL_UNGUELTIG').valid, false);

    // CLI --currentLanguage parsing
    assert.strictEqual(i18n.parseCliLanguage(['node', 'app.js', '--currentLanguage', 'zh_CN']).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseCliLanguage(['node', 'app.js', '--currentLanguage=zh_yue_Hans_CN']).appLang, 'zh-CN');
    assert.strictEqual(i18n.parseCliLanguage(['node', 'app.js', '--currentLanguage', 'en_US']).appLang, 'en');
    assert.strictEqual(i18n.parseCliLanguage(['node', 'app.js']), null);

    // Priority: live HMIContext > live HMIContext2 > CLI --currentLanguage > en, and manual override wins over all
    var cliZh = i18n.parseCliLanguage(['node', 'app.js', '--currentLanguage', 'zh_CN']);
    var hmiEn = Object.assign({ source: 'HMIContext' }, i18n.parseHmiLanguage('ENGLISCH__US'));
    var hmiZh = Object.assign({ source: 'HMIContext' }, i18n.parseHmiLanguage('CHINESISCH_SIMPLE'));
    var hmi2Zh = Object.assign({ source: 'HMIContext2' }, i18n.parseHmiLanguage('CHINESISCH_SIMPLE'));
    var hmiInvalid = Object.assign({ source: 'HMIContext' }, i18n.parseHmiLanguage('KEINE_SPRACHE'));

    assert.strictEqual(i18n.resolveLanguage('auto', null, cliZh), 'zh-CN');
    assert.strictEqual(i18n.resolveLanguage('auto', hmiEn, cliZh), 'en');
    assert.strictEqual(i18n.resolveLanguage('auto', hmiInvalid, cliZh), 'zh-CN');
    assert.strictEqual(i18n.resolveLanguage('auto', i18n.selectDetectedLanguage({ hmicontext: hmiInvalid, hmicontext2: hmi2Zh, cli: null }), null), 'zh-CN');
    assert.strictEqual(i18n.resolveLanguage('auto', i18n.selectDetectedLanguage({ hmicontext: hmiEn, hmicontext2: hmi2Zh, cli: cliZh }), cliZh), 'en');
    assert.strictEqual(i18n.resolveLanguage('zh-CN', hmiEn, null), 'zh-CN');
    assert.strictEqual(i18n.resolveLanguage('en', hmiZh, cliZh), 'en');
    assert.strictEqual(i18n.resolveLanguage('auto', null, null), 'en');
    ok('HMIContext / HMIContext2 / --currentLanguage parsing and priority rules');

    // 2. zh-CN locale completeness (RHMI static strings + all runtime keys + all ERROR_KEY_BY_CODE)
    var appSpec = JSON.parse(fs.readFileSync(path.join(APP_DIR, 'app.json'), 'utf8'));
    var zhCat = JSON.parse(fs.readFileSync(path.join(APP_DIR, 'locales', 'zh-CN.json'), 'utf8'));

    assert.strictEqual(appSpec.description.indexOf('(English UI)'), -1, 'app.json description must not include (English UI)');
    assert.ok(appSpec.signals['de.bmw.infotainment.hmi.hmicontext.HMIContext'], 'HMIContext optional signal declared');
    assert.ok(appSpec.signals['de.bmw.infotainment.hmi.hmicontext2.HMIContext2'], 'HMIContext2 optional signal declared');

    // Check every static label in app.json has an entry in zh-CN.json rhmi map
    var rhmiEnStrings = [appSpec.title];
    appSpec.screens.forEach(function (scr) {
        if (scr.title) rhmiEnStrings.push(scr.title);
        (scr.items || []).forEach(function (it) {
            if (it[2] && typeof it[2] === 'string') rhmiEnStrings.push(it[2]);
        });
        (scr.toolbarItems || []).forEach(function (tb) {
            if (tb.label) rhmiEnStrings.push(tb.label);
        });
    });
    rhmiEnStrings.forEach(function (s) {
        assert.ok(Object.prototype.hasOwnProperty.call(zhCat.rhmi, s), 'Missing rhmi translation for app.json string: ' + JSON.stringify(s));
        assert.ok(zhCat.rhmi[s] && zhCat.rhmi[s].length > 0, 'Empty rhmi translation for: ' + JSON.stringify(s));
    });

    // Check every ERROR_KEY_BY_CODE key has a non-empty Chinese translation
    Object.keys(helpers.ERROR_KEY_BY_CODE).forEach(function (code) {
        var key = helpers.ERROR_KEY_BY_CODE[code];
        assert.ok(Object.prototype.hasOwnProperty.call(zhCat.runtime, key), 'Missing zh-CN error key: ' + key);
        assert.ok(/[\u4e00-\u9fff]/.test(zhCat.runtime[key]), 'Expected Chinese characters in ' + key + ': ' + zhCat.runtime[key]);
    });

    // Scan all JS source files for .t('key' / tr(lang, 'key' calls and verify 100% presence in zh-CN.json runtime
    var jsFiles = collectJsFiles(APP_DIR);
    var usedKeys = {};
    var keyRe = /(?:\bthis\.t|\bself\.t|\btr)\s*\(\s*(?:[a-zA-Z_$][\w$]*\s*,\s*)?'([a-zA-Z0-9_.-]+)'\s*[,)]/g;
    jsFiles.forEach(function (fp) {
        if (path.basename(fp) === 'i18n.js') return;
        var src = fs.readFileSync(fp, 'utf8');
        var m;
        while ((m = keyRe.exec(src)) !== null) {
            usedKeys[m[1]] = true;
        }
    });
    Object.keys(helpers.ERROR_KEY_BY_CODE).forEach(function (c) { usedKeys[helpers.ERROR_KEY_BY_CODE[c]] = true; });
    usedKeys['langName.en'] = true;
    usedKeys['langName.zh-CN'] = true;
    Object.keys(usedKeys).forEach(function (k) {
        assert.ok(Object.prototype.hasOwnProperty.call(zhCat.runtime, k), 'Missing zh-CN runtime key used in code: ' + k);
    });
    // Also check no unused dead keys in zh-CN runtime (except dynamic langName.* and peer.type.*)
    Object.keys(zhCat.runtime).forEach(function (k) {
        if (k.indexOf('peer.type.') === 0 || k.indexOf('langName.') === 0) return;
        assert.ok(usedKeys[k], 'Unused key in zh-CN.json runtime: ' + k);
    });
    ok('zh-CN.json has 100% RHMI and runtime key coverage with zero missing or dead keys');

    // 3. ES2017 syntax & Node 8.16.2 API compliance across all app JS files
    var esErrors = checkEs2017.checkFiles(jsFiles);
    assert.deepStrictEqual(esErrors, [], 'ES2017 errors found:\n' + esErrors.join('\n'));
    ok('All app JS files pass strict Node 8.16.2 / ES2017 check (' + jsFiles.length + ' files)');

    // 4. Live RHMI StringBundle switching, CLI --currentLanguage, HMIContext live updates,
    //    and FULL-APP HmiText UTF-8 safety + slot budget audit!
    var stagedUiDescPath = path.join(ROOT, 'dist', 'localsend', 'rhmiData', 'uiDescription', 'uiDescription.json');
    var stagedEnPath = path.join(ROOT, 'dist', 'localsend', 'rhmiData', 'strings', 'en_GB.json');
    var stagedZhPath = path.join(ROOT, 'dist', 'localsend', 'rhmiData', 'strings', 'zh_CN.json');
    var stagedYuePath = path.join(ROOT, 'dist', 'localsend', 'rhmiData', 'strings', 'zh_yue_Hans_CN.json');

    // Build if staged files do not exist yet
    if (!fs.existsSync(stagedUiDescPath) || !fs.existsSync(stagedEnPath)) {
        var cp = require('child_process');
        cp.execFileSync('python3', [path.join(ROOT, 'scripts', 'build_app.py'), '--omit-sdk', 'localsend'], { cwd: ROOT, stdio: 'inherit' });
    }

    var uiDesc = JSON.parse(fs.readFileSync(stagedUiDescPath, 'utf8'));
    var enStrings = JSON.parse(fs.readFileSync(stagedEnPath, 'utf8'));
    var zhStrings = JSON.parse(fs.readFileSync(stagedZhPath, 'utf8'));
    var yueStrings = JSON.parse(fs.readFileSync(stagedYuePath, 'utf8'));

    assert.ok(Object.keys(enStrings).length <= 1024, 'en_GB.json exceeds 1024 string budget');
    assert.ok(Object.keys(zhStrings).length <= 1024, 'zh_CN.json exceeds 1024 string budget');
    assert.ok(Object.keys(yueStrings).length <= 1024, 'zh_yue_Hans_CN.json exceeds 1024 string budget');
    assert.strictEqual(zhStrings.SID_LOCALSEND_TB_RECEIVE, '接收');
    assert.strictEqual(zhStrings.SID_LOCALSEND_TB_SEND, '发送');
    assert.strictEqual(zhStrings.SID_LOCALSEND_TB_SETTINGS, '设置');
    assert.strictEqual(yueStrings.SID_LOCALSEND_TB_RECEIVE, '接收');
    assert.strictEqual(yueStrings.SID_LOCALSEND_TB_SEND, '发送');
    assert.strictEqual(yueStrings.SID_LOCALSEND_TB_SETTINGS, '设置');
    ok('Built RHMI bundles (en_GB, zh_CN, zh_yue_Hans_CN) valid and under 1024 budget (' + Object.keys(zhStrings).length + ' strings)');

    var sandbox = fs.mkdtempSync(path.join(os.tmpdir(), 'mgu-localsend-i18n-test-'));
    var dataDir = path.join(sandbox, 'data');
    var usbRoot = path.join(sandbox, 'media');
    try {
        mkdirpSync(path.join(dataDir, 'received'));
        for (var fi = 0; fi < 8; fi++) {
            fs.writeFileSync(path.join(dataDir, 'received', '行车记录_' + fi + '.mp4'), Buffer.alloc(1024, fi));
        }
        mkdirpSync(path.join(usbRoot, 'BMW_USB', '路线文件夹'));
        for (var uiIdx = 0; uiIdx < 8; uiIdx++) {
            fs.writeFileSync(path.join(usbRoot, 'BMW_USB', '文件_' + uiIdx + '.gpx'), 'gpx');
        }

        var fakeUi = createFakeRhmiFromSpec(uiDesc, enStrings);
        var settingsStore = { autoOffSec: 300 };
        var mockSettings = {
            get: function (k) { return settingsStore[k]; },
            set: function (k, v) { settingsStore[k] = v; }
        };
        var client = new StubClient();

        // Launch with --currentLanguage zh_CN -> starts in zh-CN automatically!
        var ctrl = new LocalSendUIController({
            ui: fakeUi,
            client: client,
            settings: mockSettings,
            dataDir: dataDir,
            usbRoot: usbRoot,
            version: '0.3.1',
            argv: ['node', 'app.js', '--currentLanguage', 'zh_CN'],
            baseSidStrings: enStrings
        });
        ctrl.init();
        await new Promise(function (r) { setImmediate(r); });
        client.emit('state', client.state);

        assert.strictEqual(ctrl.activeLang(), 'zh-CN');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_RECEIVE, '接收');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_SEND, '发送');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_SETTINGS, '设置');
        assert.strictEqual(fakeUi.resolvedCell('MAIN_TITLE', 'Text', 0), 'MGU LocalSend - 接收');
        assert.ok(fakeUi._toolbarTextWrites.some(function (w) { return w.comp === 'TB_RECEIVE' && w.resolved === '接收'; }));

        // Visit EVERY screen in zh-CN mode with ALL slots populated to stress-test HmiText slot budget & UTF-8 safety!
        // Receive tab + Incoming Popup + Status Popup
        client.emit('state', Object.assign({}, client.state, {
            receiving: true,
            receiveOwner: 'self',
            remainingSec: 295,
            pendingIncoming: {
                transferId: 't_zh',
                senderAlias: '张明的手机',
                totalFiles: 3,
                totalBytes: 4096,
                files: [{ fileName: '行程1.gpx' }, { fileName: '行程2.gpx' }, { fileName: '行程3.gpx' }]
            },
            activeTransfer: { direction: 'in', state: 'transferring', currentFile: '行程1.gpx', peerAlias: '张明的手机', percent: 42 }
        }));
        await new Promise(function (r) { setImmediate(r); });
        assert.strictEqual(fakeUi.resolvedCell('POP_TITLE', 'Text', 0), '收到传输请求');
        assert.strictEqual(fakeUi.resolvedCell('BTN_POP_ACCEPT_ONCE', 'Text', 0), '仅接受本次');
        assert.strictEqual(fakeUi.resolvedCell('BTN_POP_ACCEPT_TRUST', 'Text', 0), '接受并信任');
        assert.strictEqual(fakeUi.resolvedCell('BTN_POP_DECLINE', 'Text', 0), '拒绝');
        await fakeUi.click('BTN_POP_ACCEPT_ONCE');

        // Send tab (with selection + 5 peers)
        await fakeUi.click('TB_SEND');
        await fakeUi.click('BTN_PICK_USB');
        await fakeUi.click('PUSB_SLOT_1'); // selects 文件_0.gpx or folder
        if (fakeUi.isVisible('PICK_USB_FILES')) {
            await fakeUi.click('PUSB_SLOT_0');
        }
        ctrl.render();
        assert.strictEqual(fakeUi.resolvedCell('MAIN_TITLE', 'Text', 0), 'MGU LocalSend - 发送');
        assert.strictEqual(fakeUi.resolvedCell('SND_SEL_HDR', 'Text', 0), '已选文件');

        // Received Files (8 slots) + File Details
        await fakeUi.click('TB_RECEIVE');
        await fakeUi.click('BTN_RECEIVED_FILES');
        assert.strictEqual(fakeUi.resolvedCell('RECEIVED_FILES_TITLE', 'Text', 0), '已接收文件');
        await fakeUi.click('INBOX_SLOT_0');
        assert.strictEqual(fakeUi.resolvedCell('FILE_DETAILS_TITLE', 'Text', 0), '文件详情');
        await fakeUi.click('BTN_DET_USB');
        await fakeUi.close('STATUS_POPUP');
        await fakeUi.close('FILE_DETAILS');
        await fakeUi.close('RECEIVED_FILES');

        // Settings tab + Trusted Devices (6 slots) + Diagnostics + About
        await fakeUi.click('TB_SETTINGS');
        assert.strictEqual(fakeUi.resolvedCell('SET_LANGUAGE', 'Text1stRow', 0), '语言');
        assert.ok(/自动（跟随车机）/.test(fakeUi.resolvedCell('SET_LANGUAGE', 'Text2ndRow', 0)));
        assert.ok(/简体中文/.test(fakeUi.resolvedCell('SET_LANGUAGE', 'Text2ndRow', 0)));
        await fakeUi.click('SET_TRUSTED');
        assert.strictEqual(fakeUi.resolvedCell('TRUSTED_DEVICES_TITLE', 'Text', 0), '信任设备');
        await fakeUi.close('TRUSTED_DEVICES');
        await fakeUi.click('SET_DIAG');
        assert.strictEqual(fakeUi.resolvedCell('DIAGNOSTICS_TITLE', 'Text', 0), '会话诊断');
        await fakeUi.close('DIAGNOSTICS');
        await fakeUi.click('SET_ABOUT');
        assert.strictEqual(fakeUi.resolvedCell('ABOUT_TITLE', 'Text', 0), '关于');
        assert.ok(/版本 0\.3\.1/.test(fakeUi.resolvedCell('ABT_BODY', 'Text', 0)));
        await fakeUi.close('ABOUT');

        // Verify ZERO raw setValue(..., 'Text') with non-ASCII text!
        var badNonAsciiRaw = fakeUi._rawTextWrites.filter(function (w) {
            return /[^\x20-\x7e]/.test(w.val);
        });
        assert.deepStrictEqual(badNonAsciiRaw, [], 'Non-ASCII text must NEVER be written via raw Text cell: ' + JSON.stringify(badNonAsciiRaw));

        // Verify dynamic HmiText slot usage is well under 128!
        assert.ok(fakeUi._hmiText.slots.size < 128, 'Dynamic HmiText slot usage must be < 128, got ' + fakeUi._hmiText.slots.size);
        console.log('    (Full-app worst-case zh-CN HmiText dynamic slots used: ' + fakeUi._hmiText.slots.size + ' / 128)');

        // Live language cycling in Settings: auto (zh-CN) -> en -> zh-CN -> auto
        await fakeUi.click('SET_LANGUAGE');
        assert.strictEqual(settingsStore.language, 'en');
        assert.strictEqual(ctrl.activeLang(), 'en');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_RECEIVE, 'Receive');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_SETTINGS, 'Settings');
        assert.strictEqual(fakeUi.resolvedCell('MAIN_TITLE', 'Text', 0), 'MGU LocalSend - Settings');
        assert.strictEqual(fakeUi.resolvedCell('SET_LANGUAGE', 'Text1stRow', 0), 'Language');
        assert.ok(/English/.test(fakeUi.resolvedCell('SET_LANGUAGE', 'Text2ndRow', 0)));

        // Live HMIContext change while manual 'en' is set must NOT override manual choice
        await ctrl.onHmiDisplayLanguage('CHINESISCH_SIMPLE', 'HMIContext');
        assert.strictEqual(ctrl.activeLang(), 'en');

        // Cycle to manual zh-CN
        await fakeUi.click('SET_LANGUAGE');
        assert.strictEqual(settingsStore.language, 'zh-CN');
        assert.strictEqual(ctrl.activeLang(), 'zh-CN');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_RECEIVE, '接收');
        assert.strictEqual(fakeUi.resolvedCell('MAIN_TITLE', 'Text', 0), 'MGU LocalSend - 设置');

        // Cycle back to auto -> switches with live HMIContext (currently CHINESISCH_SIMPLE -> zh-CN, then ENGLISCH__US -> en)
        await fakeUi.click('SET_LANGUAGE');
        assert.strictEqual(settingsStore.language, 'auto');
        assert.strictEqual(ctrl.activeLang(), 'zh-CN');
        await ctrl.onHmiDisplayLanguage('ENGLISCH__US', 'HMIContext');
        assert.strictEqual(ctrl.activeLang(), 'en');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_SEND, 'Send');
        await ctrl.onHmiDisplayLanguage('CHINESISCH_SIMPLE', 'HMIContext');
        assert.strictEqual(ctrl.activeLang(), 'zh-CN');
        assert.strictEqual(fakeUi._stringBundleData.SID_LOCALSEND_TB_SEND, '发送');
        ok('Live RHMI StringBundle switching, HmiText UTF-8 safety, and slot budget verified');

        // 5. End-User-First Chinese Copy Audit (normal operational strings + all Chinese error messages)
        var zhNormalStrings = [];
        Object.keys(zhCat.rhmi).forEach(function (k) {
            if (k.indexOf('Diagnostic') >= 0 || k.indexOf('Session') >= 0) return;
            zhNormalStrings.push(zhCat.rhmi[k]);
        });
        Object.keys(zhCat.runtime).forEach(function (k) {
            if (k.indexOf('diag.') === 0 || k.indexOf('about.') === 0) return;
            zhNormalStrings.push(zhCat.runtime[k]);
        });
        var joinedZh = zhNormalStrings.join('\n');
        var forbiddenZh = [
            /mTLS/i, /SHA-256/i, /nftables/i, /systemd/i, /Unix socket/i, /\bdaemon\b/i, /\bIPC\b/,
            /SO_PEERCRED/, /wlan_bridge/, /\/var\/opt\//, /移植/, /官方协议/, /静态转换/, /EACCES/, /ENOSPC/
        ];
        forbiddenZh.forEach(function (re) {
            assert.strictEqual(re.test(joinedZh), false, 'Forbidden copy matched ' + re + ' in zh-CN strings');
        });
        ok('End-User-First Chinese copy audit passed with zero engineering leakage');
    } finally {
        rmrfSync(sandbox);
    }

    console.log('test_i18n.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
