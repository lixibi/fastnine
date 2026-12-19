// 九宫格拼音键盘扩展（原生 Swift 壳）。
// nsgo 键盘运行时在真机 appex 里起不来（诊断版/A/B/C 变体全不出界面），
// iOS 改原生 UIInputViewController + Go 解码核心静态库（ios/bridge）。
// 界面先出，引擎后台加载；候选栏显示加载状态/错误，截图可定位。
import UIKit

private struct T9Action: Decodable {
    let type: String
    let text: String?
    let count: Int?
}

private struct T9Reply: Decodable {
    let ready: Bool
    let err: String?
    let digits: String
    let candidates: [String]
    let composing: Bool
    let gen: Int
    let actions: [T9Action]
}

@objc(KeyboardViewController)
final class KeyboardViewController: UIInputViewController {
    // 配色与原 nsgo 版一致：深色中性底，灰青只给首选候选。
    private let colBG = UIColor(red: 0x1C / 255, green: 0x1E / 255, blue: 0x22 / 255, alpha: 1)
    private let colBar = UIColor(red: 0x23 / 255, green: 0x26 / 255, blue: 0x2C / 255, alpha: 1)
    private let colKey = UIColor(red: 0x33 / 255, green: 0x37 / 255, blue: 0x3F / 255, alpha: 1)
    private let colKeyAlt = UIColor(red: 0x28 / 255, green: 0x2C / 255, blue: 0x33 / 255, alpha: 1)
    private let colText = UIColor(red: 0xE8 / 255, green: 0xEA / 255, blue: 0xED / 255, alpha: 1)
    private let colMuted = UIColor(red: 0x9A / 255, green: 0xA0 / 255, blue: 0xA6 / 255, alpha: 1)
    private let colAccent = UIColor(red: 0x83 / 255, green: 0xA5 / 255, blue: 0x98 / 255, alpha: 1)
    private let colOnAcc = UIColor(red: 0x14 / 255, green: 0x20 / 255, blue: 0x1B / 255, alpha: 1)

    private let coreQueue = DispatchQueue(label: "t9ime.core")
    private var ready = false
    private var loadErr: String?
    private var lastDigits = ""
    private var pendingDigits: [Int32] = []
    private var applyingActions = false
    private var fullWork: DispatchWorkItem?
    private var symbolsPage = false

    private let digitsLabel = UILabel()
    private let candidateScroll = UIScrollView()
    private let candidateStack = UIStackView()
    private let keyStack = UIStackView()
    private var deleteTimer: Timer?
    private var deleteLongPressed = false
    private var punctLongPressed = false
    private var candidateLongPressed = false

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = colBG

        let height = NSLayoutConstraint(item: view!, attribute: .height, relatedBy: .equal,
                                        toItem: nil, attribute: .notAnAttribute,
                                        multiplier: 0, constant: 312)
        height.priority = UILayoutPriority(999)
        view.addConstraint(height)

        digitsLabel.textColor = colMuted
        digitsLabel.font = .monospacedSystemFont(ofSize: 13, weight: .regular)
        digitsLabel.textAlignment = .center
        digitsLabel.translatesAutoresizingMaskIntoConstraints = false
        digitsLabel.widthAnchor.constraint(equalToConstant: 72).isActive = true

        candidateStack.axis = .horizontal
        candidateStack.spacing = 6
        candidateStack.alignment = .center
        candidateStack.translatesAutoresizingMaskIntoConstraints = false
        candidateScroll.showsHorizontalScrollIndicator = false
        candidateScroll.translatesAutoresizingMaskIntoConstraints = false
        candidateScroll.addSubview(candidateStack)
        NSLayoutConstraint.activate([
            candidateStack.leadingAnchor.constraint(equalTo: candidateScroll.contentLayoutGuide.leadingAnchor, constant: 4),
            candidateStack.trailingAnchor.constraint(equalTo: candidateScroll.contentLayoutGuide.trailingAnchor, constant: -4),
            candidateStack.topAnchor.constraint(equalTo: candidateScroll.contentLayoutGuide.topAnchor),
            candidateStack.bottomAnchor.constraint(equalTo: candidateScroll.contentLayoutGuide.bottomAnchor),
            candidateStack.heightAnchor.constraint(equalTo: candidateScroll.frameLayoutGuide.heightAnchor),
        ])

        let topBar = UIStackView(arrangedSubviews: [digitsLabel, candidateScroll])
        topBar.axis = .horizontal
        topBar.backgroundColor = colBar
        topBar.translatesAutoresizingMaskIntoConstraints = false
        topBar.heightAnchor.constraint(equalToConstant: 46).isActive = true

        keyStack.axis = .vertical
        keyStack.spacing = 6
        keyStack.distribution = .fillEqually
        keyStack.translatesAutoresizingMaskIntoConstraints = false

        let root = UIStackView(arrangedSubviews: [topBar, keyStack])
        root.axis = .vertical
        root.spacing = 6
        root.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(root)
        NSLayoutConstraint.activate([
            root.leadingAnchor.constraint(equalTo: view.leadingAnchor, constant: 4),
            root.trailingAnchor.constraint(equalTo: view.trailingAnchor, constant: -4),
            root.topAnchor.constraint(equalTo: view.topAnchor, constant: 4),
            root.bottomAnchor.constraint(equalTo: view.bottomAnchor, constant: -6),
        ])

        buildKeys()
        renderCandidates([], status: "九宫格 v0.2.0 · 引擎加载中…")
        loadEngine()
    }

    override func viewWillAppear(_ animated: Bool) {
        super.viewWillAppear(animated)
        syncContext()
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        fullWork?.cancel()
        if ready && !lastDigits.isEmpty {
            callCore { t9_commit_composition() }
        }
    }

    override func textDidChange(_ textInput: UITextInput?) {
        super.textDidChange(textInput)
        if !applyingActions && lastDigits.isEmpty {
            syncContext()
        }
    }

    // MARK: - 引擎桥接

    private func loadEngine() {
        let lex = Bundle.main.path(forResource: "lexicon", ofType: "t9lx") ?? ""
        let model = Bundle.main.path(forResource: "sentence-model", ofType: "safetensors") ?? ""
        coreQueue.async { [weak self] in
            let reply = Self.decode(lex.withCString { lp in
                model.withCString { mp in t9_init(lp, mp) }
            })
            DispatchQueue.main.async {
                guard let self else { return }
                if let reply {
                    self.ready = reply.ready
                    self.loadErr = reply.err
                    self.apply(reply)
                    if reply.ready {
                        let pending = self.pendingDigits
                        self.pendingDigits = []
                        for d in pending { self.pressDigit(d) }
                    } else {
                        self.pendingDigits = []
                    }
                } else {
                    self.loadErr = "引擎初始化无响应"
                    self.renderCandidates([], status: "引擎错误：初始化无响应")
                }
            }
        }
    }

    private static func decode(_ ptr: UnsafeMutablePointer<CChar>?) -> T9Reply? {
        guard let ptr else { return nil }
        defer { t9_free(ptr) }
        let data = Data(bytes: ptr, count: strlen(ptr))
        return try? JSONDecoder().decode(T9Reply.self, from: data)
    }

    /// 在串行 core 队列上调用 Go 核心，回复回主队列应用。
    private func callCore(_ work: @escaping () -> UnsafeMutablePointer<CChar>?) {
        coreQueue.async { [weak self] in
            let reply = Self.decode(work())
            DispatchQueue.main.async {
                guard let self, let reply else { return }
                self.ready = reply.ready
                if let err = reply.err { self.loadErr = err }
                self.apply(reply)
            }
        }
    }

    private func apply(_ reply: T9Reply) {
        lastDigits = reply.digits
        digitsLabel.text = reply.digits
        applyingActions = true
        for action in reply.actions {
            switch action.type {
            case "insert":
                if let text = action.text, !text.isEmpty {
                    textDocumentProxy.insertText(text)
                }
            case "marked":
                let text = action.text ?? ""
                textDocumentProxy.setMarkedText(text, selectedRange: NSRange(location: text.utf16.count, length: 0))
            case "delete":
                for _ in 0..<(action.count ?? 1) { textDocumentProxy.deleteBackward() }
            case "next":
                advanceToNextInputMode()
            case "dismiss":
                dismissKeyboard()
            default:
                break
            }
        }
        applyingActions = false

        if !reply.candidates.isEmpty {
            renderCandidates(reply.candidates, status: nil)
        } else if let err = loadErr, !err.isEmpty {
            renderCandidates([], status: "引擎错误：\(err)")
        } else if !ready {
            renderCandidates([], status: "九宫格 v0.2.0 · 引擎加载中…")
        } else if reply.digits.isEmpty {
            renderCandidates([], status: "九宫格 v0.2.0")
        } else {
            renderCandidates([], status: "无候选")
        }
        candidateScroll.setContentOffset(.zero, animated: false)
    }

    private func syncContext() {
        guard ready, lastDigits.isEmpty else { return }
        let before = textDocumentProxy.documentContextBeforeInput ?? ""
        callCore { before.withCString { t9_sync_context($0) } }
    }

    private func scheduleFull(gen: Int) {
        fullWork?.cancel()
        let work = DispatchWorkItem { [weak self] in
            self?.callCore { t9_refresh_full(Int32(gen)) }
        }
        fullWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.28, execute: work)
    }

    // MARK: - 按键动作

    private func pressDigit(_ d: Int32) {
        if !ready {
            pendingDigits.append(d)
            digitsLabel.text = pendingDigits.map { String(UnicodeScalar(UInt8($0))) }.joined()
            return
        }
        // 代次要等回复才知道：先记下本次调用，回复里带 gen 再排 Full。
        coreQueue.async { [weak self] in
            let reply = Self.decode(t9_press_digit(d))
            DispatchQueue.main.async {
                guard let self, let reply else { return }
                self.apply(reply)
                self.scheduleFull(gen: reply.gen)
            }
        }
    }

    @objc private func digitTapped(_ sender: UIButton) {
        pressDigit(Int32(sender.tag))
    }

    @objc private func symbolTapped(_ sender: UIButton) {
        guard let text = sender.title(for: .normal) else { return }
        if ready {
            callCore { text.withCString { t9_insert_symbol($0) } }
        } else {
            textDocumentProxy.insertText(text)
        }
    }

    @objc private func punctTapped(_ sender: UIButton) {
        if punctLongPressed { punctLongPressed = false; return }
        insertSymbolText("，")
    }

    @objc private func punctLongPressed(_ gesture: UILongPressGestureRecognizer) {
        if gesture.state == .began {
            punctLongPressed = true
            insertSymbolText("。")
        }
    }

    private func insertSymbolText(_ text: String) {
        if ready {
            callCore { text.withCString { t9_insert_symbol($0) } }
        } else {
            textDocumentProxy.insertText(text)
        }
    }

    @objc private func deleteTapped() {
        if deleteLongPressed { deleteLongPressed = false; return }
        if ready {
            callCore { t9_backspace() }
        } else if !pendingDigits.isEmpty {
            pendingDigits.removeLast()
            digitsLabel.text = pendingDigits.map { String(UnicodeScalar(UInt8($0))) }.joined()
        } else {
            textDocumentProxy.deleteBackward()
        }
    }

    @objc private func deleteLongPressed(_ gesture: UILongPressGestureRecognizer) {
        switch gesture.state {
        case .began:
            deleteLongPressed = true
            if ready {
                callCore { t9_backspace_all() }
                deleteTimer = Timer.scheduledTimer(withTimeInterval: 0.12, repeats: true) { [weak self] _ in
                    self?.callCore { t9_backspace() }
                }
            }
        case .ended, .cancelled, .failed:
            deleteTimer?.invalidate()
            deleteTimer = nil
        default:
            break
        }
    }

    @objc private func spaceTapped() {
        if ready {
            callCore { t9_space() }
        } else {
            textDocumentProxy.insertText(" ")
        }
    }

    @objc private func enterTapped() {
        if ready {
            callCore { t9_enter() }
        } else {
            textDocumentProxy.insertText("\n")
        }
    }

    @objc private func globeTapped() {
        advanceToNextInputMode()
    }

    @objc private func pageTapped() {
        symbolsPage.toggle()
        buildKeys()
    }

    @objc private func candidateTapped(_ sender: UIButton) {
        if candidateLongPressed { candidateLongPressed = false; return }
        let i = Int32(sender.tag)
        callCore { t9_choose(i, 0) }
    }

    @objc private func candidateLongPressed(_ gesture: UILongPressGestureRecognizer) {
        if gesture.state == .began, let btn = gesture.view as? UIButton {
            candidateLongPressed = true
            let i = Int32(btn.tag)
            callCore { t9_choose(i, 1) }
        }
    }

    // MARK: - 界面构建

    private func renderCandidates(_ candidates: [String], status: String?) {
        for sub in candidateStack.arrangedSubviews {
            candidateStack.removeArrangedSubview(sub)
            sub.removeFromSuperview()
        }
        if let status {
            let label = UILabel()
            label.text = status
            label.textColor = colMuted
            label.font = .systemFont(ofSize: 14)
            candidateStack.addArrangedSubview(label)
            return
        }
        for (i, text) in candidates.enumerated() {
            let btn = UIButton(type: .system)
            btn.tag = i
            btn.setTitle(text, for: .normal)
            btn.titleLabel?.font = .systemFont(ofSize: 17)
            btn.layer.cornerRadius = 6
            btn.contentEdgeInsets = UIEdgeInsets(top: 4, left: 10, bottom: 4, right: 10)
            if i == 0 {
                btn.backgroundColor = colAccent
                btn.setTitleColor(colOnAcc, for: .normal)
            } else {
                btn.backgroundColor = colKey
                btn.setTitleColor(colText, for: .normal)
            }
            btn.addTarget(self, action: #selector(candidateTapped(_:)), for: .touchUpInside)
            let lp = UILongPressGestureRecognizer(target: self, action: #selector(candidateLongPressed(_:)))
            lp.minimumPressDuration = 0.45
            btn.addGestureRecognizer(lp)
            candidateStack.addArrangedSubview(btn)
        }
    }

    private func makeKey(title: String, subtitle: String? = nil, alt: Bool = false,
                         fontSize: CGFloat = 20) -> UIButton {
        let btn = UIButton(type: .system)
        btn.backgroundColor = alt ? colKeyAlt : colKey
        btn.layer.cornerRadius = 8
        btn.titleLabel?.numberOfLines = 2
        btn.titleLabel?.textAlignment = .center
        if let subtitle {
            let text = NSMutableAttributedString(
                string: title + "\n",
                attributes: [.font: UIFont.systemFont(ofSize: fontSize), .foregroundColor: colText])
            text.append(NSAttributedString(
                string: subtitle,
                attributes: [.font: UIFont.systemFont(ofSize: 10), .foregroundColor: colMuted]))
            btn.setAttributedTitle(text, for: .normal)
        } else {
            btn.setTitle(title, for: .normal)
            btn.setTitleColor(colText, for: .normal)
            btn.titleLabel?.font = .systemFont(ofSize: fontSize)
        }
        return btn
    }

    private func row(_ keys: [UIButton], widths: [CGFloat]? = nil) -> UIStackView {
        let stack = UIStackView(arrangedSubviews: keys)
        stack.axis = .horizontal
        stack.spacing = 6
        stack.distribution = .fill
        if let widths, widths.count == keys.count {
            for i in 1..<keys.count {
                keys[i].widthAnchor.constraint(
                    equalTo: keys[0].widthAnchor,
                    multiplier: widths[i] / widths[0]).isActive = true
            }
        } else {
            for i in 1..<keys.count {
                keys[i].widthAnchor.constraint(equalTo: keys[0].widthAnchor).isActive = true
            }
        }
        return stack
    }

    private func digitKey(_ digit: Int, letters: String) -> UIButton {
        let btn = makeKey(title: String(digit), subtitle: letters)
        btn.tag = 48 + digit // ASCII
        btn.addTarget(self, action: #selector(digitTapped(_:)), for: .touchUpInside)
        return btn
    }

    private func bottomRow(pageTitle: String) -> UIStackView {
        let globe = makeKey(title: "🌐", alt: true, fontSize: 17)
        globe.addTarget(self, action: #selector(globeTapped), for: .touchUpInside)
        let page = makeKey(title: pageTitle, alt: true, fontSize: 15)
        page.addTarget(self, action: #selector(pageTapped), for: .touchUpInside)
        let space = makeKey(title: "空格", fontSize: 15)
        space.addTarget(self, action: #selector(spaceTapped), for: .touchUpInside)
        let del = makeKey(title: "⌫", alt: true, fontSize: 19)
        del.addTarget(self, action: #selector(deleteTapped), for: .touchUpInside)
        let lp = UILongPressGestureRecognizer(target: self, action: #selector(deleteLongPressed(_:)))
        lp.minimumPressDuration = 0.45
        del.addGestureRecognizer(lp)
        let enter = makeKey(title: "换行", alt: true, fontSize: 15)
        enter.addTarget(self, action: #selector(enterTapped), for: .touchUpInside)
        return row([globe, page, space, del, enter], widths: [1, 1, 2.2, 1, 1])
    }

    private func buildKeys() {
        for sub in keyStack.arrangedSubviews {
            keyStack.removeArrangedSubview(sub)
            sub.removeFromSuperview()
        }
        if symbolsPage {
            let rows: [[String]] = [
                ["1", "2", "3", "4", "5"],
                ["6", "7", "8", "9", "0"],
                ["，", "。", "？", "！", "、"],
                ["；", "：", "“", "”", "…"],
            ]
            for r in rows {
                let keys = r.map { s -> UIButton in
                    let btn = makeKey(title: s, fontSize: 18)
                    btn.addTarget(self, action: #selector(symbolTapped(_:)), for: .touchUpInside)
                    return btn
                }
                keyStack.addArrangedSubview(row(keys))
            }
            keyStack.addArrangedSubview(bottomRow(pageTitle: "拼音"))
        } else {
            let punct = makeKey(title: "，。", alt: true, fontSize: 17)
            punct.addTarget(self, action: #selector(punctTapped(_:)), for: .touchUpInside)
            let lp = UILongPressGestureRecognizer(target: self, action: #selector(punctLongPressed(_:)))
            lp.minimumPressDuration = 0.45
            punct.addGestureRecognizer(lp)
            keyStack.addArrangedSubview(row([punct, digitKey(2, letters: "ABC"), digitKey(3, letters: "DEF")]))
            keyStack.addArrangedSubview(row([digitKey(4, letters: "GHI"), digitKey(5, letters: "JKL"), digitKey(6, letters: "MNO")]))
            keyStack.addArrangedSubview(row([digitKey(7, letters: "PQRS"), digitKey(8, letters: "TUV"), digitKey(9, letters: "WXYZ")]))
            keyStack.addArrangedSubview(bottomRow(pageTitle: "123"))
        }
    }
}
