'use strict';
/**
 * main.js - LocalSend entry point for BMW iDrive 7 (MGU OAP).
 *
 * Strictly on-demand: startType is "manually" so zero process runs unless opened.
 * Subscribes to VehicleCondition as an early-stop trigger when the car powers down.
 *
 * Strict Node 8.16.2 (ES2017): no optional chaining, no ??, no object spread.
 */
var mgu = require('./kit/mgu');
var LocalSendClient = require('./mgu_localsend_client').LocalSendClient;
var LocalSendUIController = require('./ui_controller').LocalSendUIController;
var createToolbarIconSetter = require('./kit/toolbar_icon').createToolbarIconSetter;

var SLEEP_MAP = {
    PARKEN_BN_NIO: 1,
    PARKEN_BN_IO: 2,
    STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG: 3,
    WOHNEN: 5,
    FAHREN: 10
};

function isPowerOffCondition(v) {
    if (v === undefined || v === null) return false;
    var raw = (typeof v === 'object' && v.statusConditionVehicle !== undefined) ? v.statusConditionVehicle : v;
    var n = typeof raw === 'number' ? raw : SLEEP_MAP[String(raw)];
    return n !== undefined && n <= 3;
}

mgu.run({
    start: function (ctx) {
        var ui = ctx.ui;
        var signals = ctx.signals;
        var log = ctx.log;

        var client = new LocalSendClient({
            autoReconnect: true,
            reconnectMs: 3000
        });

        var tbIcons = createToolbarIconSetter({
            appId: 'localsend',
            ui: ui,
            dataDir: ctx.dataDir,
            log: log
        });

        var ctrl = new LocalSendUIController({
            ui: ui,
            client: client,
            log: log,
            version: (ctx.spec && ctx.spec.version) || '0.2.2',
            setToolbarIcon: tbIcons.setIcon
        });

        ctrl.init();
        client.start();

        // Early-stop trigger when ignition switches off (daemon also cleans up directly on SIGTERM).
        var vcSub = null;
        if (signals && typeof signals.watch === 'function') {
            signals.watch('de.bmw.infrastructure.VehicleCondition', '1', {
                VehicleCondition: function (v) {
                    if (isPowerOffCondition(v)) {
                        log.info('VehicleCondition indicates standby/off; stopping active sharing');
                        ctrl.onVehicleSleep();
                    }
                }
            }, log).then(function (sub) {
                vcSub = sub;
            }).catch(function () {});
        }

        // Periodic refresh of countdown/confirmation labels while visible.
        var tick = setInterval(function () {
            try { ctrl.render(); } catch (e) { log.error('render tick', e); }
        }, 1000);
        if (tick.unref) tick.unref();

        return {
            stop: function () {
                clearInterval(tick);
                try { if (vcSub && typeof vcSub.stop === 'function') vcSub.stop(); } catch (e) {}
                try { ctrl.onVehicleSleep(); } catch (e) {}
                try { tbIcons.dispose(); } catch (e) {}
                try { client.close(); } catch (e) {}
            }
        };
    }
});
