#!/usr/bin/env python3
"""从诊断版 .app 派生 A/B/C 三个变体 IPA（只改切分变量）。
A: RequestsOpenAccess=1, ldid, TEAMID entitlements
B: codesign ad-hoc（生成 _CodeSignature）, TEAMID entitlements
C: ldid, entitlements 规范化（无 TEAMID, application-identifier=bundle id）
每变体独立 bundle id 与键盘名，可同时安装。
用法: make_variants.py <源.app路径> <输出目录>
"""
import plistlib, shutil, subprocess, sys, os, zipfile

src, outdir = sys.argv[1], sys.argv[2]
os.makedirs(outdir, exist_ok=True)

def ent_plist(path, app_id, style):
    if style == "teamid":
        d = {"application-identifier": f"TEAMID.{app_id}",
             "com.apple.developer.team-identifier": "TEAMID",
             "get-task-allow": True}
    else:  # minimal
        d = {"application-identifier": app_id, "get-task-allow": True}
    with open(path, "wb") as f:
        plistlib.dump(d, f)

def load(p):
    with open(p, "rb") as f: return plistlib.load(f)
def save(p, d):
    with open(p, "wb") as f: plistlib.dump(d, f, fmt=plistlib.FMT_BINARY)

for letter, open_access, sign, ent_style in [
    ("a", True,  "ldid",     "teamid"),
    ("b", False, "codesign", "teamid"),
    ("c", False, "ldid",     "minimal"),
]:
    L = letter.upper()
    app_id = f"com.lixining.t9ime.{letter}"
    kb_id = f"{app_id}.keyboard"
    name = f"九宫格{L}"
    work = f"/tmp/var-{letter}"
    shutil.rmtree(work, ignore_errors=True)
    payload = os.path.join(work, "Payload")
    app = os.path.join(payload, f"{name}.app")
    os.makedirs(payload)
    shutil.copytree(src, app)
    # 去掉资源（诊断版本来就没有，保险）
    for fn in ("lexicon.t9lx", "sentence-model.safetensors"):
        for d in (app, os.path.join(app, "PlugIns/Keyboard.appex")):
            p = os.path.join(d, fn)
            if os.path.exists(p): os.remove(p)
    # 主 app plist
    ip = os.path.join(app, "Info.plist"); d = load(ip)
    d["CFBundleIdentifier"] = app_id
    d["CFBundleName"] = name; d["CFBundleDisplayName"] = name
    save(ip, d)
    exe = d["CFBundleExecutable"]
    # appex plist
    kp = os.path.join(app, "PlugIns/Keyboard.appex/Info.plist"); k = load(kp)
    k["CFBundleIdentifier"] = kb_id
    k["CFBundleName"] = name; k["CFBundleDisplayName"] = name
    k["NSExtension"]["NSExtensionAttributes"]["RequestsOpenAccess"] = open_access
    save(kp, k)
    kb_exe = k["CFBundleExecutable"]
    ent_app = f"/tmp/ent-{letter}-app.plist"; ent_kb = f"/tmp/ent-{letter}-kb.plist"
    ent_plist(ent_app, app_id, ent_style); ent_plist(ent_kb, kb_id, ent_style)
    appex = os.path.join(app, "PlugIns/Keyboard.appex")
    if sign == "ldid":
        subprocess.run(["ldid", f"-S{ent_kb}", os.path.join(appex, kb_exe)], check=True)
        subprocess.run(["ldid", f"-S{ent_app}", os.path.join(app, exe)], check=True)
    else:
        subprocess.run(["codesign", "--force", "--sign", "-", "--generate-entitlement-der",
                        "--entitlements", ent_kb, appex], check=True)
        subprocess.run(["codesign", "--force", "--sign", "-", "--generate-entitlement-der",
                        "--entitlements", ent_app, app], check=True)
        subprocess.run(["codesign", "-dv", app])
        subprocess.run(["codesign", "-dv", appex])
    out = os.path.join(outdir, f"fastnine-{letter}.ipa")
    if os.path.exists(out): os.remove(out)
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
        for root, dirs, files in os.walk(os.path.join(work, "Payload")):
            for fn in files:
                full = os.path.join(root, fn)
                z.write(full, os.path.relpath(full, work))
    print(f"variant {L}: {out} {os.path.getsize(out)} bytes open_access={open_access} sign={sign} ent={ent_style}")
