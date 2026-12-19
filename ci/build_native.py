#!/usr/bin/env python3
"""原生 Swift 壳 + Go 核心静态库组装 IPA（CI macOS runner 上跑）。

nsgo 键盘运行时在真机 appex 里起不来（诊断版/A/B/C 变体全不出界面），
iOS 改原生 UIInputViewController 壳，Go 解码核心编 c-archive 静态链接。
签名：ldid 伪签名 + 规范化 entitlements（变体 C 样式，巨魔保留）。
前置：resources/lexicon.t9lx 与 resources/sentence-model.safetensors 已备好。
用法: python3 ci/build_native.py [输出 IPA 路径]
"""
import hashlib, os, plistlib, shutil, subprocess, sys, zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = sys.argv[1] if len(sys.argv) > 1 else os.path.join(ROOT, "fastnine.ipa")
VERSION = "0.2.0"
APP_ID = "com.lixining.t9ime"
KB_ID = APP_ID + ".keyboard"
BUILD = os.path.join(ROOT, "build-native")
PAYLOAD = os.path.join(BUILD, "Payload")
APP = os.path.join(PAYLOAD, "九宫格.app")
APPEX = os.path.join(APP, "PlugIns", "Keyboard.appex")


def run(cmd, env=None):
    print("+", " ".join(cmd), flush=True)
    subprocess.run(cmd, check=True, cwd=ROOT, env=env)


def write_plist(path, d):
    with open(path, "wb") as f:
        plistlib.dump(d, f, fmt=plistlib.FMT_BINARY)


def entitlements(path, app_id):
    # 变体 C 规范化样式：无 TEAMID 占位，application-identifier=bundle id。
    write_plist(path, {"application-identifier": app_id, "get-task-allow": True})


def main():
    for res in ("lexicon.t9lx", "sentence-model.safetensors"):
        p = os.path.join(ROOT, "resources", res)
        if not os.path.exists(p):
            sys.exit(f"缺资源 {p}")
    shutil.rmtree(BUILD, ignore_errors=True)
    os.makedirs(APPEX)

    sdk = subprocess.check_output(
        ["xcrun", "--sdk", "iphoneos", "--show-sdk-path"], text=True).strip()
    clang = subprocess.check_output(["xcrun", "-f", "clang"], text=True).strip()
    print("sdk:", sdk)

    # 1) Go 解码核心 -> iOS arm64 静态库
    archive = os.path.join(BUILD, "libt9core.a")
    env = dict(os.environ)
    env.update({
        "GOOS": "ios", "GOARCH": "arm64", "CGO_ENABLED": "1",
        "CC": f"{clang} -arch arm64 -isysroot {sdk} -miphoneos-version-min=15.0",
    })
    run(["go", "build", "-buildmode=c-archive", "-trimpath",
         "-ldflags", "-s -w", "-o", archive, "./ios/bridge"], env=env)
    print("archive:", os.path.getsize(archive))

    swift_common = ["xcrun", "-sdk", "iphoneos", "swiftc",
                    "-target", "arm64-apple-ios15.0", "-O", "-parse-as-library",
                    "-framework", "UIKit", "-framework", "Foundation"]

    # 2) 主 app（极简：启用说明 + 测试输入框）
    run(swift_common + [os.path.join(ROOT, "ios/app/main.swift"),
                        "-o", os.path.join(APP, "FastNine")])

    # 3) 键盘 appex（-application-extension + NSExtensionMain 入口）
    run(swift_common + [
        "-application-extension",
        "-import-objc-header", os.path.join(ROOT, "ios/bridge/t9core.h"),
        os.path.join(ROOT, "ios/keyboard/KeyboardViewController.swift"),
        archive, "-lresolv",
        "-Xlinker", "-e", "-Xlinker", "_NSExtensionMain",
        "-o", os.path.join(APPEX, "Keyboard"),
    ])

    # 4) 资源进 appex（词库 mmap 只读 + 神经模型）
    for res in ("lexicon.t9lx", "sentence-model.safetensors"):
        shutil.copy2(os.path.join(ROOT, "resources", res), os.path.join(APPEX, res))

    # 5) Info.plist
    write_plist(os.path.join(APP, "Info.plist"), {
        "CFBundleDevelopmentRegion": "zh-Hans",
        "CFBundleDisplayName": "九宫格",
        "CFBundleExecutable": "FastNine",
        "CFBundleIdentifier": APP_ID,
        "CFBundleInfoDictionaryVersion": "6.0",
        "CFBundleName": "九宫格",
        "CFBundlePackageType": "APPL",
        "CFBundleShortVersionString": VERSION,
        "CFBundleVersion": VERSION,
        "LSRequiresIPhoneOS": True,
        "MinimumOSVersion": "15.0",
        "UIDeviceFamily": [1, 2],
        "UILaunchScreen": {},
        "UISupportedInterfaceOrientations": [
            "UIInterfaceOrientationPortrait",
            "UIInterfaceOrientationLandscapeLeft",
            "UIInterfaceOrientationLandscapeRight",
        ],
    })
    write_plist(os.path.join(APPEX, "Info.plist"), {
        "CFBundleDevelopmentRegion": "zh-Hans",
        "CFBundleDisplayName": "九宫格",
        "CFBundleExecutable": "Keyboard",
        "CFBundleIdentifier": KB_ID,
        "CFBundleInfoDictionaryVersion": "6.0",
        "CFBundleName": "九宫格",
        "CFBundlePackageType": "XPC!",
        "CFBundleShortVersionString": VERSION,
        "CFBundleVersion": VERSION,
        "MinimumOSVersion": "15.0",
        "UIDeviceFamily": [1, 2],
        "NSExtension": {
            "NSExtensionPointIdentifier": "com.apple.keyboard-service",
            "NSExtensionPrincipalClass": "KeyboardViewController",
            "NSExtensionAttributes": {
                "IsASCIICapable": True,
                "PrefersRightToLeft": False,
                "PrimaryLanguage": "zh-Hans",
                "RequestsOpenAccess": False,
            },
        },
    })

    # 6) ldid 伪签名（appex 先、主 app 后）
    ent_app = os.path.join(BUILD, "ent-app.plist")
    ent_kb = os.path.join(BUILD, "ent-kb.plist")
    entitlements(ent_app, APP_ID)
    entitlements(ent_kb, KB_ID)
    run(["ldid", f"-S{ent_kb}", os.path.join(APPEX, "Keyboard")])
    run(["ldid", f"-S{ent_app}", os.path.join(APP, "FastNine")])

    # 7) 打包 + 验收打印
    if os.path.exists(OUT):
        os.remove(OUT)
    with zipfile.ZipFile(OUT, "w", zipfile.ZIP_DEFLATED) as z:
        for root, _dirs, files in os.walk(PAYLOAD):
            for fn in files:
                full = os.path.join(root, fn)
                z.write(full, os.path.relpath(full, BUILD))
    data = open(OUT, "rb").read()
    print(f"IPA: {OUT} {len(data)} bytes sha256={hashlib.sha256(data).hexdigest()}")
    with zipfile.ZipFile(OUT) as z:
        for info in z.infolist():
            print(f"  {info.file_size:>10}  {info.filename}")
    for exe in (os.path.join(APP, "FastNine"), os.path.join(APPEX, "Keyboard")):
        out = subprocess.check_output(["file", exe], text=True).strip()
        print(out)
        subprocess.run(["ldid", "-e", exe])


if __name__ == "__main__":
    main()
