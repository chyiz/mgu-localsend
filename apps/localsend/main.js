'use strict';
/**
 * main.js - LocalSend entry point for BMW iDrive 7 (MGU OAP).
 *
 * Strictly on-demand: startType is "manually" so zero process runs unless opened.
 * Subscribes to VehicleCondition as an early-stop trigger when the car powers down,
 * and to optional HMIContext/HMIContext2 for automatic iDrive display language matching.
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
            settings: ctx.settings,
            dataDir: ctx.dataDir,
            usbRoot: '/media',
            log: log,
            version: (ctx.spec && ctx.spec.version) || '',
            setToolbarIcon: tbIcons.setIcon,
            argv: process.argv
        });

        ctrl.init();
        client.start();

        var subs = [];
        var wasPowerOff = false;
        if (signals && typeof signals.watch === 'function') {
            signals.watch('de.bmw.infrastructure.VehicleCondition', '1', {
                VehicleCondition: function (v) {
                    if (isPowerOffCondition(v)) {
                        var hadSession = typeof ctrl.hasActiveSession === 'function' ? ctrl.hasActiveSession() : false;
                        if (!wasPowerOff || hadSession) {
                            log.info('VehicleCondition indicates standby/off; stopping active session');
                        }
                        wasPowerOff = true;
                        ctrl.onVehicleSleep();
                    } else {
                        wasPowerOff = false;
                    }
                }
            }, log).then(function (sub) {
                if (sub) subs.push(sub);
            }).catch(function () {});

            signals.watch('de.bmw.infotainment.hmi.hmicontext.HMIContext', 'HMI_CID', {
                currentDisplayLanguage: function (v) {
                    ctrl.onHmiDisplayLanguage(v, 'HMIContext');
                }
            }, log).then(function (sub) {
                if (sub) subs.push(sub);
            }).catch(function () {});

            signals.watch('de.bmw.infotainment.hmi.hmicontext2.HMIContext2', '1', {
                currentDisplayLanguage: function (v) {
                    ctrl.onHmiDisplayLanguage(v, 'HMIContext2');
                }
            }, log).then(function (sub) {
                if (sub) subs.push(sub);
            }).catch(function () {});
        }

        var tick = setInterval(function () {
            try { ctrl.render(); } catch (e) { log.error('render tick', e); }
        }, 1000);
        if (tick.unref) tick.unref();

        return {
            stop: function () {
                clearInterval(tick);
                for (var i = 0; i < subs.length; i++) {
                    try { if (subs[i] && typeof subs[i].stop === 'function') subs[i].stop(); } catch (e) {}
                }
                try { ctrl.onVehicleSleep(); } catch (e) {}
                try { tbIcons.dispose(); } catch (e) {}
                try { client.close(); } catch (e) {}
            }
        };
    }
});
