'use strict';
/**
 * toolbar_icon.js - In-place ToolbarIcon updater for BMW iDrive 7 ToolBarButton components.
 *
 * Updates the 3 permanent toolbar buttons (Receive / Send / Settings) without ever
 * toggling Visible (which causes BMW's iDrive 7 HMI toolBar to reorder buttons).
 *
 * Supports both pre-registered static ResourceIds and per-run dynamic ResourceBundle
 * handles (matching kit/runtime/mgu.js and robertn_waze_cluster.js).
 *
 * Strict Node 8.16.2 (ES2017): no optional chaining, no ??, no object spread.
 */
var fs = require('fs');
var path = require('path');

function createToolbarIconSetter(opts) {
    var ui = opts && opts.ui;
    var log = (opts && opts.log) || { info: function () {}, warn: function () {} };
    var runTag = (opts && opts.runTag) || Date.now().toString(36);
    var uid = process.getuid ? process.getuid() : 0;
    var tmpDir = (opts && opts.tmpDir) || path.join('/tmp', 'mgu-tb-localsend-' + uid);
    var rhmiResDir = (opts && opts.rhmiResDir) || (opts && opts.dataDir
        ? path.resolve(opts.dataDir, '..', 'rhmiData', 'resources')
        : path.resolve(__dirname, '..', '..', 'rhmiData', 'resources'));
    var fallbackImgDir = (opts && opts.fallbackImgDir) || path.resolve(__dirname, '..', 'rhmiData', 'variantGroups', 'Common', 'images');

    var stagedCache = Object.create(null); // iconFile -> Promise<{ stagedPath, handle, rb }>
    var createdPaths = []; // { path, rb }
    var useRam = true;
    var loggedMode = false;

    // Remove stale temp icon files from earlier runs
    try {
        if (fs.existsSync(tmpDir)) {
            fs.readdirSync(tmpDir).forEach(function (f) {
                try { fs.unlinkSync(path.join(tmpDir, f)); } catch (e) {}
            });
        }
    } catch (e) {}

    function getBundle(comp) {
        if (comp && typeof comp.getResourceBundle === 'function') return comp.getResourceBundle();
        if (ui && ui.rhmi && typeof ui.rhmi.getResourceBundle === 'function') return ui.rhmi.getResourceBundle();
        return null;
    }

    function lookupStatic(rb, iconFile) {
        if (!rb || typeof rb.getResourceHandle !== 'function') return null;
        var keys = [iconFile, path.join(rhmiResDir, iconFile)];
        for (var i = 0; i < keys.length; i++) {
            try {
                var h = rb.getResourceHandle(keys[i]);
                if (h !== undefined && h !== null) {
                    return { key: keys[i], handle: h };
                }
            } catch (e) {}
        }
        return null;
    }

    function readSourceIcon(iconFile) {
        var candidates = [path.join(rhmiResDir, iconFile), path.join(fallbackImgDir, iconFile)];
        for (var i = 0; i < candidates.length; i++) {
            try {
                if (fs.existsSync(candidates[i])) return fs.readFileSync(candidates[i]);
            } catch (e) {}
        }
        return null;
    }

    function writeStagedIcon(iconFile, data, preferRam) {
        if (preferRam) {
            try {
                try { fs.mkdirSync(tmpDir, 0o755); } catch (e) { if (e.code !== 'EEXIST') throw e; }
                try { fs.chmodSync(tmpDir, 0o755); } catch (e) {}
                var ramPath = path.join(tmpDir, 'tb_' + runTag + '_' + iconFile);
                fs.writeFileSync(ramPath, data);
                try { fs.chmodSync(ramPath, 0o644); } catch (e) {}
                return ramPath;
            } catch (e) {
                useRam = false;
                log.warn('toolbar icon RAM staging failed: ' + (e && e.message ? e.message : String(e)));
            }
        }
        try { fs.mkdirSync(rhmiResDir, 0o755); } catch (e) { if (e.code !== 'EEXIST') throw e; }
        var resPath = path.join(rhmiResDir, 'dyn_tb_' + runTag + '_' + iconFile);
        fs.writeFileSync(resPath, data);
        try { fs.chmodSync(resPath, 0o644); } catch (e) {}
        return resPath;
    }

    function ensureDynamicHandle(rb, iconFile) {
        if (stagedCache[iconFile]) return stagedCache[iconFile];
        var data = readSourceIcon(iconFile);
        if (!data) {
            return Promise.reject(new Error('toolbar icon file not found: ' + iconFile));
        }

        function attempt(preferRam) {
            var staged = writeStagedIcon(iconFile, data, preferRam);
            return Promise.resolve(rb.createResourceHandles([staged])).then(function () {
                var handle = null;
                if (typeof rb.getResourceHandle === 'function') {
                    try { handle = rb.getResourceHandle(staged); } catch (e) { handle = null; }
                }
                createdPaths.push({ path: staged, rb: rb });
                return { stagedPath: staged, handle: handle, rb: rb };
            }).catch(function (err) {
                if (preferRam) {
                    useRam = false;
                    log.warn('toolbar icon handle in RAM refused (' + (err && err.message ? err.message : String(err)) + '); retrying in resources/');
                    return attempt(false);
                }
                throw err;
            });
        }

        stagedCache[iconFile] = attempt(useRam).catch(function (err) {
            delete stagedCache[iconFile];
            throw err;
        });
        return stagedCache[iconFile];
    }

    function applyCell(comp, val, valType) {
        return Promise.resolve().then(function () {
            return comp.setValue('ToolbarIcon', val, valType);
        });
    }

    function setIcon(compName, iconFile) {
        var comp = ui && typeof ui.comp === 'function' ? ui.comp(compName) : null;
        if (!comp || typeof comp.setValue !== 'function') return Promise.resolve();

        var rb = getBundle(comp);
        var staticInfo = lookupStatic(rb, iconFile);
        if (staticInfo) {
            return applyCell(comp, staticInfo.key, 'ResourceId').catch(function () {
                return applyCell(comp, staticInfo.handle, 'Asset');
            }).then(function () {
                if (!loggedMode) {
                    loggedMode = true;
                    log.info('toolbar icon swap (' + compName + ' -> ' + iconFile + ', static)');
                }
            }).catch(function (err) {
                log.warn('toolbar icon static update failed (' + compName + ' -> ' + iconFile + '): ' + (err && err.message ? err.message : String(err)));
            });
        }

        if (rb && typeof rb.createResourceHandles === 'function') {
            return ensureDynamicHandle(rb, iconFile).then(function (info) {
                if (info.handle !== undefined && info.handle !== null) {
                    return applyCell(comp, info.handle, 'Asset').catch(function () {
                        return applyCell(comp, info.stagedPath, 'ResourceId');
                    });
                }
                return applyCell(comp, info.stagedPath, 'ResourceId');
            }).then(function () {
                if (!loggedMode) {
                    loggedMode = true;
                    log.info('toolbar icon swap (' + compName + ' -> ' + iconFile + ', dynamic)');
                }
            }).catch(function (err) {
                log.warn('toolbar icon dynamic update failed (' + compName + ' -> ' + iconFile + '): ' + (err && err.message ? err.message : String(err)));
            });
        }

        return applyCell(comp, iconFile, 'ResourceId').catch(function (err) {
            log.warn('toolbar icon update failed (' + compName + ' -> ' + iconFile + '): ' + (err && err.message ? err.message : String(err)));
        });
    }

    function dispose() {
        var items = createdPaths.slice();
        createdPaths = [];
        stagedCache = Object.create(null);
        items.forEach(function (entry) {
            if (entry.rb && typeof entry.rb.destroyResourceHandles === 'function') {
                Promise.resolve(entry.rb.destroyResourceHandles([entry.path])).catch(function () {});
            }
            try { fs.unlinkSync(entry.path); } catch (e) {}
        });
    }

    return {
        setIcon: setIcon,
        dispose: dispose
    };
}

module.exports = {
    createToolbarIconSetter: createToolbarIconSetter
};
