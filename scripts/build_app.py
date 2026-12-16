#!/usr/bin/env python3
"""MGU LocalSend app builder: extends the vendored idrive7-apps kit build.py with
factory-verified BMW iDrive 7 RHMI container types used by Design 1:
  - player (LT_State_Wide_Player) with ChildState -> toolBar
  - toolBar (type="toolBar") with toolBarCheckBox / toolBarButton + ResourceId icons
  - popUp (LT_State_PopupSmall, stackConsumer="false")
  - overlay (LT_State_Overlay, Timeout + LT_Table_Overlay_4Row_1TextDyn)
  - separator components inside List layoutGroups
  - static PNG resources from apps/<id>/resources/*.png copied into both .tgz and .mgu
"""
import json
import os
import shutil
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, '..'))
KIT_TOOLS = os.path.join(REPO_ROOT, 'vendor', 'cauliflowermossgrape-idrive7-apps', 'kit', 'tools')
sys.path.insert(0, KIT_TOOLS)

import build as kit_build  # noqa: E402

kit_build.ROOT = REPO_ROOT
kit_build.APPS = os.path.join(REPO_ROOT, 'apps')
kit_build.DIST = os.path.join(REPO_ROOT, 'dist')
kit_build.SDK = os.path.join(REPO_ROOT, 'oap-sdk')

# Add factory-verified BMW iDrive 7 widgets beyond kit_build.WIDGETS.
kit_build.WIDGETS['separator'] = ('separator', None, {2: 1})
kit_build.WIDGETS['popupbutton'] = ('button', None, {3: 3})
kit_build.WIDGETS['overlaytext'] = ('label', 'LT_Table_Overlay_4Row_1TextDyn', {3: 0})


def build_ui_extended(spec, language='en', hmi='ID7'):
    """Generate application.xml + uiDescription.json supporting BMW native
    LT_State_Wide_Player + toolBar + LT_State_PopupSmall + LT_State_Overlay."""
    if hmi != 'ID7':
        return _orig_build_ui(spec, language=language, hmi=hmi)

    app = spec['id']
    nid = kit_build.Ids()
    strings = {kit_build.sid(app, 'TITLE'): spec['title']}
    xml = ['<?xml version="1.0" encoding="UTF-8"?>', '<application>']
    ui = {'schemaVersion': '1.3.0', 'containers': {}}
    screens = list(spec.get('screens', []))

    # Pre-assign container IDs so player <-> toolBar and parentState cross-references resolve cleanly.
    state_ids = {}
    for scr in screens:
        state_ids[scr['name']] = nid()
    main_id = state_ids[screens[0]['name']] if screens else None

    def text_row(key, text, cell='Text'):
        s = kit_build.sid(app, key)
        strings[s] = text
        return {cell: {'value': s, 'type': 'StringId'}}

    def comp(kind, name, rows=None, extra_props=None, cells=None):
        ctype, widget, props = kit_build.WIDGETS[kind]
        cid = nid()
        p = dict(props)
        if extra_props:
            for k, v in extra_props.items():
                p[int(k)] = v
        open_tag = f'            <component id="{cid}" type="{ctype}"'
        if widget:
            open_tag += f' widget="{widget}"'
        if p:
            x = [open_tag + '>']
            x += [f'                <property id="{k}" value="{v}"/>' for k, v in p.items()]
            x.append('            </component>')
        else:
            x = [open_tag + '/>']
        c = {'type': ctype, 'name': name}
        pj = {}
        if 1 in p:
            pj['Enabled'] = {'value': p[1], 'type': 'UInt'}
        if 2 in p:
            pj['Visible'] = {'value': p[2], 'type': 'UInt'}
        if 3 in p:
            pj['Focusable'] = {'value': p[3], 'type': 'UInt'}
        if pj:
            c['properties'] = pj
        if rows is not None:
            c['rows'] = rows
        if cells is not None:
            c['cells'] = cells
        return cid, x, c

    def build_list_items(raw_items):
        out = []
        for it in raw_items:
            kindi, name = it[0], it[1]
            label = it[2] if len(it) > 2 else ''
            extra = it[3] if len(it) > 3 and isinstance(it[3], dict) else None
            if kindi == 'separator':
                out.append(comp('separator', name, rows=[{}], extra_props=extra))
            elif kindi == 'twocol':
                rows = [
                    {
                        'Text1stCol': {'value': kit_build.hmi_text(label), 'type': 'Text'},
                        'Text2ndCol': {'value': '', 'type': 'Text'},
                    }
                ]
                out.append(comp(kindi, name, rows=rows, extra_props=extra))
            elif kindi == 'tworow':
                rows = [
                    {
                        'Text1stRow': {'value': kit_build.hmi_text(label), 'type': 'Text'},
                        'Text2ndRow': {'value': '', 'type': 'Text'},
                    }
                ]
                out.append(comp(kindi, name, rows=rows, extra_props=extra))
            else:
                rows = [text_row(name, label)] if label else [{'Text': {'value': '', 'type': 'Text'}}]
                out.append(comp(kindi, name, rows=rows, extra_props=extra))
        return out

    for scr in screens:
        cid = state_ids[scr['name']]
        kind = scr.get('kind', 'menu')

        if kind == 'toolBar':
            parent_name = scr.get('parentState')
            parent_id = state_ids.get(parent_name, main_id)
            cont = {
                'type': 'toolBar',
                'name': scr['name'],
                'properties': {'ParentState': {'value': parent_id, 'type': 'UInt'}},
                'components': {},
            }
            x = [
                f'    <container id="{cid}" type="toolBar">',
                f'        <property id="9" value="{parent_id}"/>',
            ]
            tb_items = []
            for btn in scr.get('toolbarItems', []):
                btype = btn.get('type', 'toolBarButton')
                bwidget = btn.get('widget')
                bname = btn['name']
                blabel = btn.get('label', '')
                bicon = btn['icon']
                bvis = 0 if btn.get('visible') in (0, False) else 1
                bid = nid()
                sid_key = kit_build.sid(app, bname)
                strings[sid_key] = blabel
                bx = [
                    f'            <component id="{bid}" type="{btype}"'
                    + (f' widget="{bwidget}">' if bwidget else '>'),
                    f'                <property id="2" value="{bvis}"/>',
                    '                <property id="3" value="1"/>',
                    '                <property id="1" value="1"/>',
                    '            </component>',
                ]
                bc = {
                    'type': btype,
                    'name': bname,
                    'properties': {
                        'Visible': {'value': bvis, 'type': 'UInt'},
                        'Focusable': {'value': 1, 'type': 'UInt'},
                        'Enabled': {'value': 1, 'type': 'UInt'},
                    },
                    'cells': {
                        'ToolbarText': {'value': sid_key, 'type': 'StringId'},
                        'ToolbarIcon': {'value': bicon, 'type': 'ResourceId'},
                    },
                }
                tb_items.append((bid, bx, bc))
            gid = nid()
            x.append(f'        <layoutGroup id="{gid}" name="List">')
            x.append('            <property id="3" value="1"/>')
            for ccid, cx, cc in tb_items:
                x += cx
                cont['components'][str(ccid)] = cc
            x.append('        </layoutGroup>')
            x.append('    </container>')
            xml += x
            ui['containers'][str(cid)] = cont
            continue

        if kind == 'popUp':
            widget = scr.get('widget', 'LT_State_PopupSmall')
            cont = {'type': 'popUp', 'name': scr['name'], 'components': {}}
            touch_attr = ' touchClosable="true"' if scr.get('touchClosable') else ''
            x = [f'    <container id="{cid}" type="popUp" widget="{widget}" stackConsumer="false"{touch_attr}>']
            items = build_list_items(scr.get('items', []))
            gid = nid()
            x.append(f'        <layoutGroup id="{gid}" name="List">')
            x.append('            <property id="3" value="1"/>')
            for ccid, cx, cc in items:
                x += cx
                cont['components'][str(ccid)] = cc
            x.append('        </layoutGroup>')
            x.append('    </container>')
            xml += x
            ui['containers'][str(cid)] = cont
            continue

        if kind == 'overlay':
            widget = scr.get('widget', 'LT_State_Overlay')
            timeout_ms = int(scr.get('timeout', 3500))
            cont = {
                'type': 'overlay',
                'name': scr['name'],
                'properties': {'Timeout': {'value': timeout_ms, 'type': 'UInt'}},
                'components': {},
            }
            x = [
                f'    <container id="{cid}" type="overlay" widget="{widget}">',
                f'        <property id="13" value="{timeout_ms}"/>',
            ]
            items = build_list_items(scr.get('items', []))
            gid = nid()
            x.append(f'        <layoutGroup id="{gid}" name="Table">')
            for ccid, cx, cc in items:
                x += cx
                cont['components'][str(ccid)] = cc
            x.append('        </layoutGroup>')
            x.append('    </container>')
            xml += x
            ui['containers'][str(cid)] = cont
            continue

        if kind == 'player':
            widget = scr.get('widget', 'LT_State_Wide_Player')
            cont = {'type': 'player', 'name': scr['name'], 'components': {}}
            x = [f'    <container id="{cid}" type="player" widget="{widget}">']
            tb_name = scr.get('toolbar')
            if tb_name and tb_name in state_ids:
                tb_id = state_ids[tb_name]
                x.append(f'        <property id="10" value="{tb_id}"/>')
                cont.setdefault('properties', {})['ChildState'] = {'value': tb_id, 'type': 'UInt'}
            items = build_list_items(scr.get('items', []))
            tid = nid()
            title_comp = (
                tid,
                [f'            <component id="{tid}" type="title"/>'],
                {
                    'type': 'title',
                    'name': scr['name'] + '_TITLE',
                    'rows': [text_row(scr['name'] + '_TITLE', scr.get('title', spec['title']))],
                },
            )
            groups = [('Titlebar', [title_comp]), ('List', items)]
            for gname, gitems in groups:
                gid = nid()
                x.append(f'        <layoutGroup id="{gid}" name="{gname}">')
                if gname != 'Titlebar':
                    x.append('            <property id="3" value="1"/>')
                for ccid, cx, cc in gitems:
                    x += cx
                    cont['components'][str(ccid)] = cc
                x.append('        </layoutGroup>')
            x.append('    </container>')
            xml += x
            ui['containers'][str(cid)] = cont
            continue

        # Standard state screen (LT_State_Wide for menu/settings, LT_State_Regular_ContentHidden for list)
        widget = 'LT_State_Wide' if kind in ('settings', 'menu') else 'LT_State_Regular_ContentHidden'
        cont = {'type': 'state', 'name': scr['name'], 'components': {}}
        x = [f'    <container id="{cid}" type="state" widget="{widget}">']
        if cid != main_id and scr.get('parent', True):
            parent_name = scr.get('parentState')
            parent_id = state_ids.get(parent_name, main_id)
            x.append(f'        <property id="9" value="{parent_id}"/>')
            cont['properties'] = {'ParentState': {'value': parent_id, 'type': 'UInt'}}
        items = build_list_items(scr.get('items', []))
        tid = nid()
        title_comp = (
            tid,
            [f'            <component id="{tid}" type="title"/>'],
            {
                'type': 'title',
                'name': scr['name'] + '_TITLE',
                'rows': [text_row(scr['name'] + '_TITLE', scr.get('title', spec['title']))],
            },
        )
        groups = [('List', items), ('Titlebar', [title_comp])]
        for gname, gitems in groups:
            gid = nid()
            x.append(f'        <layoutGroup id="{gid}" name="{gname}">')
            if gname != 'Titlebar':
                x.append('            <property id="3" value="1"/>')
            for ccid, cx, cc in gitems:
                x += cx
                cont['components'][str(ccid)] = cc
            x.append('        </layoutGroup>')
        x.append('    </container>')
        xml += x
        ui['containers'][str(cid)] = cont

    xml.append('</application>')
    return '\n'.join(xml) + '\n', ui, strings, state_ids


_orig_build_ui = kit_build.build_ui
kit_build.build_ui = build_ui_extended

_orig_make_icon = kit_build.make_icon
_orig_gz_header_free = kit_build.gz_header_free
_current_app_id = [None]


def make_icon_with_resources(spec, out_path):
    """Copy apps/<id>/resources/*.png next to the icon so toolbar ResourceIds
    ship inside the .tgz package (and record app_id for .mgu copy)."""
    _orig_make_icon(spec, out_path)
    app_id = spec['id']
    _current_app_id[0] = app_id
    res_src = os.path.join(kit_build.APPS, app_id, 'toolbar_icons')
    if os.path.isdir(res_src):
        img_dir = os.path.dirname(out_path)
        for fname in sorted(os.listdir(res_src)):
            if fname.endswith('.png'):
                shutil.copy(os.path.join(res_src, fname), os.path.join(img_dir, fname))


def gz_header_free_with_resources(path):
    """Ensure apps/<id>/resources/*.png are also in stage/rhmiData/resources/
    before packing the .mgu archive (after build.py creates that directory)."""
    app_id = _current_app_id[0]
    if app_id:
        res_src = os.path.join(kit_build.APPS, app_id, 'toolbar_icons')
        stage_res = os.path.join(kit_build.DIST, app_id, 'rhmiData', 'resources')
        if os.path.isdir(res_src) and os.path.isdir(stage_res):
            for fname in sorted(os.listdir(res_src)):
                if fname.endswith('.png'):
                    shutil.copy(os.path.join(res_src, fname), os.path.join(stage_res, fname))
    return _orig_gz_header_free(path)


kit_build.make_icon = make_icon_with_resources
kit_build.gz_header_free = gz_header_free_with_resources

# Also ignore apps/<id>/resources/ when copying JS sources into source/javascript/
# (already filtered by build.py which only copies .js/.json/.pack/.txt, so PNGs are skipped cleanly).

if __name__ == '__main__':
    kit_build.main()
