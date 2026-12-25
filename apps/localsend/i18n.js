'use strict';
/**
 * i18n.js - Multilingual catalog, BMW iDrive CommonTypes.Language decoder,
 * CLI --currentLanguage parser, and runtime/RHMI translation helpers.
 *
 * Strict Node 8.16.2 (ES2017): no optional chaining, no ??, no object spread.
 */
var fs = require('fs');
var path = require('path');

var SUPPORTED_LANGS = ['en', 'zh-CN'];
var LANG_CHOICES = ['auto', 'en', 'zh-CN'];
var LANG_FALLBACK_NAMES = {
    en: 'English',
    'zh-CN': '简体中文'
};

var HMI_BY_NUM = {
    0: 'KEINE_SPRACHE',
    1: 'DEUTSCH',
    2: 'ENGLISCH__UK',
    3: 'ENGLISCH__US',
    4: 'SPANISCH',
    5: 'ITALIENISCH',
    6: 'FRANZOESISCH',
    7: 'FLAEMISCH',
    8: 'NIEDERLAENDISCH',
    9: 'ARABISCH',
    10: 'CHINESISCH_TRADITIONELL',
    11: 'CHINESISCH_SIMPLE',
    12: 'KOREANISCH',
    13: 'JAPANISCH',
    14: 'RUSSISCH',
    15: 'FRANZOESISCH__CA',
    16: 'SPANISCH__US',
    17: 'PORTUGIESISCH',
    18: 'POLNISCH',
    19: 'GRIECHISCH',
    20: 'TUERKISCH',
    21: 'UNGARISCH',
    22: 'RUMAENISCH',
    23: 'SCHWEDISCH',
    24: 'PORTUGIESISCH__BR',
    25: 'KANTONESISCH_TRADITIONELL',
    26: 'KANTONESISCH_SIMPLE',
    27: 'SLOWAKISCH',
    28: 'TSCHECHISCH',
    29: 'SLOWENISCH',
    30: 'DAENISCH',
    31: 'NORWEGISCH',
    32: 'FINNISCH',
    33: 'INDONESISCH',
    34: 'THAI',
    35: 'HEBRAEISCH_IVRIT',
    36: 'VIETNAMESISCH',
    37: 'UKRAINISCH',
    255: 'SIGNAL_UNGUELTIG'
};

var HMI_LANGUAGE_META = {
    DEUTSCH: { locale: 'de-DE', sdkFile: 'de_DE', appLang: 'en' },
    ENGLISCH__UK: { locale: 'en-GB', sdkFile: 'en_GB', appLang: 'en' },
    ENGLISCH__US: { locale: 'en-US', sdkFile: 'en_US', appLang: 'en' },
    SPANISCH: { locale: 'es-ES', sdkFile: 'es_ES', appLang: 'en' },
    SPANISCH__US: { locale: 'es-MX', sdkFile: 'es_MX', appLang: 'en' },
    ITALIENISCH: { locale: 'it-IT', sdkFile: 'it_IT', appLang: 'en' },
    FRANZOESISCH: { locale: 'fr-FR', sdkFile: 'fr_FR', appLang: 'en' },
    FRANZOESISCH__CA: { locale: 'fr-CA', sdkFile: 'fr_FR', appLang: 'en' },
    FLAEMISCH: { locale: 'nl-BE', sdkFile: 'nl_NL', appLang: 'en' },
    NIEDERLAENDISCH: { locale: 'nl-NL', sdkFile: 'nl_NL', appLang: 'en' },
    ARABISCH: { locale: 'ar-AE', sdkFile: 'ar_AE', appLang: 'en' },
    CHINESISCH_TRADITIONELL: { locale: 'zh-TW', sdkFile: 'zh_TW', appLang: 'en' },
    CHINESISCH_SIMPLE: { locale: 'zh-CN', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    KANTONESISCH_TRADITIONELL: { locale: 'zh-HK', sdkFile: 'zh_TW', appLang: 'en' },
    KANTONESISCH_SIMPLE: { locale: 'zh-CN', sdkFile: 'zh_yue_Hans_CN', appLang: 'zh-CN' },
    KOREANISCH: { locale: 'ko-KR', sdkFile: 'ko_KR', appLang: 'en' },
    JAPANISCH: { locale: 'ja-JP', sdkFile: 'ja_JP', appLang: 'en' },
    RUSSISCH: { locale: 'ru-RU', sdkFile: 'ru_RU', appLang: 'en' },
    PORTUGIESISCH: { locale: 'pt-PT', sdkFile: 'pt_PT', appLang: 'en' },
    PORTUGIESISCH__BR: { locale: 'pt-BR', sdkFile: 'pt_BR', appLang: 'en' },
    POLNISCH: { locale: 'pl-PL', sdkFile: 'pl_PL', appLang: 'en' },
    GRIECHISCH: { locale: 'el-GR', sdkFile: 'el_GR', appLang: 'en' },
    TUERKISCH: { locale: 'tr-TR', sdkFile: 'tr_TR', appLang: 'en' },
    UNGARISCH: { locale: 'hu-HU', sdkFile: 'hu_HU', appLang: 'en' },
    RUMAENISCH: { locale: 'ro-RO', sdkFile: 'ro_RO', appLang: 'en' },
    SCHWEDISCH: { locale: 'sv-SE', sdkFile: 'sv_SE', appLang: 'en' },
    SLOWAKISCH: { locale: 'sk-SK', sdkFile: 'sk_SK', appLang: 'en' },
    TSCHECHISCH: { locale: 'cs-CZ', sdkFile: 'cs_CZ', appLang: 'en' },
    SLOWENISCH: { locale: 'sl-SI', sdkFile: 'sl_SI', appLang: 'en' },
    DAENISCH: { locale: 'da-DK', sdkFile: 'da_DK', appLang: 'en' },
    NORWEGISCH: { locale: 'nb-NO', sdkFile: 'nb_NO', appLang: 'en' },
    FINNISCH: { locale: 'fi-FI', sdkFile: 'fi_FI', appLang: 'en' },
    INDONESISCH: { locale: 'id-ID', sdkFile: 'id_ID', appLang: 'en' },
    THAI: { locale: 'th-TH', sdkFile: 'th_TH', appLang: 'en' },
    HEBRAEISCH_IVRIT: { locale: 'he-IL', sdkFile: 'he_IL', appLang: 'en' },
    VIETNAMESISCH: { locale: 'vi-VN', sdkFile: 'vi_VN', appLang: 'en' },
    UKRAINISCH: { locale: 'uk-UA', sdkFile: 'uk_UA', appLang: 'en' }
};

var ISO_LANGUAGE_META = {
    en: { enumName: 'ENGLISCH__US', locale: 'en-US', sdkFile: 'en_US', appLang: 'en' },
    'en-us': { enumName: 'ENGLISCH__US', locale: 'en-US', sdkFile: 'en_US', appLang: 'en' },
    'en-gb': { enumName: 'ENGLISCH__UK', locale: 'en-GB', sdkFile: 'en_GB', appLang: 'en' },
    zh: { enumName: 'CHINESISCH_SIMPLE', locale: 'zh-CN', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    'zh-cn': { enumName: 'CHINESISCH_SIMPLE', locale: 'zh-CN', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    'zh-hans': { enumName: 'CHINESISCH_SIMPLE', locale: 'zh-CN', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    'zh-hans-cn': { enumName: 'CHINESISCH_SIMPLE', locale: 'zh-CN', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    'zh-sg': { enumName: 'CHINESISCH_SIMPLE', locale: 'zh-SG', sdkFile: 'zh_CN', appLang: 'zh-CN' },
    'zh-yue-hans-cn': { enumName: 'KANTONESISCH_SIMPLE', locale: 'zh-CN', sdkFile: 'zh_yue_Hans_CN', appLang: 'zh-CN' }
};

var localeCache = Object.create(null);

function loadLocaleCatalog(lang) {
    if (!lang || lang === 'en') return null;
    if (Object.prototype.hasOwnProperty.call(localeCache, lang)) return localeCache[lang];
    var jsonPath = path.join(__dirname, 'locales', lang + '.json');
    try {
        if (fs.existsSync(jsonPath)) {
            localeCache[lang] = JSON.parse(fs.readFileSync(jsonPath, 'utf8'));
            return localeCache[lang];
        }
    } catch (e) { /* ignore malformed or missing locale */ }
    localeCache[lang] = { rhmi: {}, runtime: {} };
    return localeCache[lang];
}

function parseHmiLanguage(rawVal) {
    if (rawVal === undefined || rawVal === null) return null;
    var inner = rawVal;
    if (typeof inner === 'object') {
        if (inner.name !== undefined) inner = inner.name;
        else if (inner.value !== undefined) inner = inner.value;
    }
    if (typeof inner === 'number') {
        if (!isFinite(inner)) return null;
        var name = HMI_BY_NUM[inner];
        if (!name || name === 'KEINE_SPRACHE' || name === 'SIGNAL_UNGUELTIG') {
            return { raw: inner, enumName: name || ('NUM_' + inner), locale: '', sdkFile: '', appLang: '', valid: false };
        }
        var meta = HMI_LANGUAGE_META[name] || { locale: '', sdkFile: '', appLang: 'en' };
        return {
            raw: inner,
            enumName: name,
            locale: meta.locale,
            sdkFile: meta.sdkFile,
            appLang: meta.appLang,
            valid: true
        };
    }
    var rawStr = String(inner || '').trim();
    if (!rawStr) return null;
    var upper = rawStr.toUpperCase();
    if (upper === 'KEINE_SPRACHE' || upper === 'SIGNAL_UNGUELTIG' || upper === 'UNDEFINED' || upper === 'INVALID') {
        return { raw: rawStr, enumName: upper, locale: '', sdkFile: '', appLang: '', valid: false };
    }
    if (/^\d+$/.test(upper)) return parseHmiLanguage(Number(upper));
    if (HMI_LANGUAGE_META[upper]) {
        var metaByEnum = HMI_LANGUAGE_META[upper];
        return {
            raw: rawStr,
            enumName: upper,
            locale: metaByEnum.locale,
            sdkFile: metaByEnum.sdkFile,
            appLang: metaByEnum.appLang,
            valid: true
        };
    }
    var normIso = rawStr.toLowerCase().replace(/_/g, '-');
    if (ISO_LANGUAGE_META[normIso]) {
        var m = ISO_LANGUAGE_META[normIso];
        return {
            raw: rawStr,
            enumName: m.enumName,
            locale: m.locale,
            sdkFile: m.sdkFile,
            appLang: m.appLang,
            valid: true
        };
    }
    var prefix = normIso.split('-')[0];
    if (prefix === 'zh') {
        var isTrad = /(?:^|-)(?:tw|hk|mo|hant)(?:$|-)/.test(normIso);
        if (isTrad) {
            return { raw: rawStr, enumName: 'CHINESISCH_TRADITIONELL', locale: rawStr, sdkFile: 'zh_TW', appLang: 'en', valid: true };
        }
        return { raw: rawStr, enumName: 'CHINESISCH_SIMPLE', locale: rawStr, sdkFile: 'zh_CN', appLang: 'zh-CN', valid: true };
    }
    if (prefix === 'en') {
        return { raw: rawStr, enumName: 'ENGLISCH__US', locale: rawStr, sdkFile: 'en_US', appLang: 'en', valid: true };
    }
    return {
        raw: rawStr,
        enumName: upper,
        locale: rawStr,
        sdkFile: '',
        appLang: 'en',
        valid: true
    };
}

function parseCliLanguage(argv) {
    var list = Array.isArray(argv) ? argv : (typeof process !== 'undefined' && Array.isArray(process.argv) ? process.argv : []);
    var raw = '';
    for (var i = 0; i < list.length; i++) {
        var arg = String(list[i] || '');
        if (arg === '--currentLanguage' && i + 1 < list.length) {
            raw = String(list[i + 1] || '');
            i += 1;
        } else if (arg.indexOf('--currentLanguage=') === 0) {
            raw = arg.slice('--currentLanguage='.length);
        }
    }
    if (!raw) return null;
    var parsed = parseHmiLanguage(raw);
    if (!parsed) return null;
    return Object.assign({ source: 'cli' }, parsed);
}

function normalizeActiveLang(val) {
    if (!val) return 'en';
    var s = String(val).toLowerCase().replace(/_/g, '-').trim();
    if (s === 'zh-cn' || s === 'zh' || s === 'zh-hans' || s === 'zh-hans-cn' || s === 'zh-sg' || s === 'zh-yue-hans-cn') {
        return 'zh-CN';
    }
    return 'en';
}

function normalizeLanguageSetting(val) {
    var s = String(val || 'auto').toLowerCase().replace(/_/g, '-').trim();
    if (s === 'zh-cn' || s === 'zh' || s === 'zh-hans' || s === 'zh-hans-cn' || s === 'zh-sg' || s === 'zh-yue-hans-cn') {
        return 'zh-CN';
    }
    if (s === 'en' || s === 'en-us' || s === 'en-gb') return 'en';
    return 'auto';
}

function selectDetectedLanguage(bySource) {
    if (!bySource || typeof bySource !== 'object') return null;
    var primary = bySource.hmicontext || null;
    var secondary = bySource.hmicontext2 || null;
    var cli = bySource.cli || null;
    if (primary && primary.valid) return primary;
    if (secondary && secondary.valid) return secondary;
    if (cli && cli.valid) return cli;
    if (primary) return primary;
    if (secondary) return secondary;
    return cli;
}

function resolveLanguage(settingVal, detectedInfo, cliInfo) {
    var mode = normalizeLanguageSetting(settingVal);
    if (mode !== 'auto') return mode;
    if (detectedInfo && detectedInfo.valid && detectedInfo.appLang && SUPPORTED_LANGS.indexOf(detectedInfo.appLang) >= 0) {
        return detectedInfo.appLang;
    }
    if (cliInfo && cliInfo.valid && cliInfo.appLang && SUPPORTED_LANGS.indexOf(cliInfo.appLang) >= 0) {
        return cliInfo.appLang;
    }
    return 'en';
}

function formatTemplate(str, args) {
    if (!args || !args.length) return str;
    return String(str).replace(/\{(\d+)\}/g, function (m, idxStr) {
        var idx = Number(idxStr);
        return (idx >= 0 && idx < args.length && args[idx] !== undefined && args[idx] !== null)
            ? String(args[idx])
            : '';
    });
}

function tr(lang, key, fallbackText) {
    var args = Array.prototype.slice.call(arguments, 3);
    var tpl = fallbackText !== undefined ? fallbackText : key;
    var eff = normalizeActiveLang(lang);
    if (eff !== 'en') {
        var cat = loadLocaleCatalog(eff);
        var rt = cat && cat.runtime;
        if (rt && Object.prototype.hasOwnProperty.call(rt, key)) {
            tpl = rt[key];
        }
    }
    return formatTemplate(tpl, args);
}

function trRhmi(lang, enText) {
    var s = String(enText == null ? '' : enText);
    var eff = normalizeActiveLang(lang);
    if (eff === 'en') return s;
    var cat = loadLocaleCatalog(eff);
    var rhmi = cat && cat.rhmi;
    if (rhmi && Object.prototype.hasOwnProperty.call(rhmi, s)) return rhmi[s];
    return s;
}

module.exports = {
    SUPPORTED_LANGS: SUPPORTED_LANGS,
    LANG_CHOICES: LANG_CHOICES,
    LANG_FALLBACK_NAMES: LANG_FALLBACK_NAMES,
    HMI_BY_NUM: HMI_BY_NUM,
    HMI_LANGUAGE_META: HMI_LANGUAGE_META,
    loadLocaleCatalog: loadLocaleCatalog,
    parseHmiLanguage: parseHmiLanguage,
    parseCliLanguage: parseCliLanguage,
    normalizeActiveLang: normalizeActiveLang,
    normalizeLanguageSetting: normalizeLanguageSetting,
    selectDetectedLanguage: selectDetectedLanguage,
    resolveLanguage: resolveLanguage,
    tr: tr,
    trRhmi: trRhmi
};
