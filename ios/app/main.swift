// 九宫格拼音容器应用：启用说明 + 测试输入框。
// 键盘本体是 PlugIns/Keyboard.appex（原生 Swift 壳 + Go 解码核心）。
import UIKit

@main
final class AppDelegate: UIResponder, UIApplicationDelegate {
    var window: UIWindow?

    func application(_ application: UIApplication,
                     didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?) -> Bool {
        let window = UIWindow(frame: UIScreen.main.bounds)
        window.rootViewController = ViewController()
        window.makeKeyAndVisible()
        self.window = window
        return true
    }
}

final class ViewController: UIViewController {
    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = UIColor(red: 0x1C / 255, green: 0x1E / 255, blue: 0x22 / 255, alpha: 1)

        let title = UILabel()
        title.text = "九宫格拼音 v0.2.0"
        title.textColor = UIColor(red: 0xE8 / 255, green: 0xEA / 255, blue: 0xED / 255, alpha: 1)
        title.font = .boldSystemFont(ofSize: 24)

        let guide = UILabel()
        guide.text = """
        启用：设置 → 通用 → 键盘 → 键盘 → 添加新键盘，选「九宫格」。

        整句打拼音数字串，模糊音不用管（前后鼻音打错也行），
        停顿一下候选会用神经模型重排；点候选逐词上屏，
        长按候选整句上屏，空格上屏首选。

        试试打 54624264，看首选是不是「经常」。
        """
        guide.textColor = UIColor(red: 0x9A / 255, green: 0xA0 / 255, blue: 0xA6 / 255, alpha: 1)
        guide.font = .systemFont(ofSize: 15)
        guide.numberOfLines = 0

        let test = UITextView()
        test.backgroundColor = UIColor(red: 0x23 / 255, green: 0x26 / 255, blue: 0x2C / 255, alpha: 1)
        test.textColor = UIColor(red: 0xE8 / 255, green: 0xEA / 255, blue: 0xED / 255, alpha: 1)
        test.font = .systemFont(ofSize: 17)
        test.layer.cornerRadius = 10
        test.text = "在这里试打："

        let stack = UIStackView(arrangedSubviews: [title, guide, test])
        stack.axis = .vertical
        stack.spacing = 16
        stack.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo: view.safeAreaLayoutGuide.leadingAnchor, constant: 20),
            stack.trailingAnchor.constraint(equalTo: view.safeAreaLayoutGuide.trailingAnchor, constant: -20),
            stack.topAnchor.constraint(equalTo: view.safeAreaLayoutGuide.topAnchor, constant: 24),
            test.heightAnchor.constraint(equalToConstant: 160),
        ])
    }
}
