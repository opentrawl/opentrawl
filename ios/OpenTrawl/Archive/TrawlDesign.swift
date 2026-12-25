import OpenTrawlMobileCore
import SwiftUI
import TrawlClient

enum TrawlDesign {
    enum Space {
        static let xs: CGFloat = 4
        static let sm: CGFloat = 8
        static let md: CGFloat = 14
        static let lg: CGFloat = 20
    }

    enum Radius {
        static let control: CGFloat = 6
        static let surface: CGFloat = 10
        static let appIconFraction: CGFloat = 0.2237
    }

    enum Shape {
        static let control = RoundedRectangle(cornerRadius: Radius.control, style: .continuous)
        static let surface = RoundedRectangle(cornerRadius: Radius.surface, style: .continuous)
    }

    enum Colors {
        static let surface = Color(uiColor: .secondarySystemGroupedBackground)
        static let hairline = Color(uiColor: .separator)
        static let matchRed = dynamic(light: (0.788, 0.118, 0.071), dark: (0.941, 0.353, 0.302))
        static let messageBubble = Color.primary.opacity(0.06)
        static let ownMessageBubble = dynamic(light: (0.855, 0.961, 0.882), dark: (0.118, 0.263, 0.165))
        static let ownMessageBubbleBorder = dynamic(light: (0.569, 0.824, 0.635), dark: (0.251, 0.529, 0.341), alpha: 0.65)
        static let selectBlue = Color.blue
        static let selectBlueSurface = Color.blue.opacity(0.14)
        static let warningAmber = Color.orange
        static let warningAmberText = dynamic(light: (0.631, 0.361, 0.027), dark: (0.941, 0.694, 0.267))

        static func dynamic(light: (Double, Double, Double), dark: (Double, Double, Double), alpha: Double = 1) -> Color {
            Color(uiColor: UIColor { traits in
                let rgb = traits.userInterfaceStyle == .dark ? dark : light
                return UIColor(red: rgb.0, green: rgb.1, blue: rgb.2, alpha: alpha)
            })
        }
    }

    enum Typography {
        static let pageTitle = Font.title2.weight(.semibold)
        static let itemTitle = Font.headline
        static let sectionHeader = Font.headline
        static let body = Font.subheadline
        static let bodyEmphasis = Font.subheadline.weight(.semibold)
        static let meta = Font.footnote
        static let smallLabel = Font.caption
        static let smallNumber = Font.caption.monospacedDigit()
        static let monoSmall = Font.footnote.monospacedDigit()
        static let code = Font.footnote.monospaced()
    }
}

extension Color {
    init?(hexadecimalRGB: String) {
        let digits = hexadecimalRGB.hasPrefix("#") ? hexadecimalRGB.dropFirst() : Substring(hexadecimalRGB)
        guard digits.count == 6, let value = UInt32(digits, radix: 16) else { return nil }
        self.init(
            .sRGB,
            red: Double((value >> 16) & 0xFF) / 255,
            green: Double((value >> 8) & 0xFF) / 255,
            blue: Double(value & 0xFF) / 255
        )
    }
}

struct ArchiveAppBranding: Equatable {
    let symbolName: String
    let accent: Color

    static let fallback = ArchiveAppBranding(symbolName: "shippingbox.fill", accent: .gray)

    init(symbolName: String, accent: Color) {
        self.symbolName = symbolName
        self.accent = accent
    }

    init(source: HomeArchiveSourceSummary) {
        let symbol = source.symbolName.isEmpty ? Self.fallback.symbolName : source.symbolName
        self.init(
            symbolName: UIImage(systemName: symbol) == nil ? Self.fallback.symbolName : symbol,
            accent: Color(hexadecimalRGB: source.accentColorHex) ?? Self.fallback.accent
        )
    }

    var laneColor: Color {
        let resolved = UIColor(accent)
        return Color(uiColor: UIColor { traits in
            var white: CGFloat = 0
            resolved.getWhite(&white, alpha: nil)
            return traits.userInterfaceStyle == .dark && white < 0.25 ? .label : resolved
        })
    }
}

struct ArchiveAppIcon: View {
    let branding: ArchiveAppBranding
    let size: CGFloat

    var body: some View {
        Image(systemName: branding.symbolName)
            .font(.system(size: size * 0.48, weight: .semibold))
            .foregroundStyle(.white)
            .frame(width: size, height: size)
            .background(
                branding.accent.gradient,
                in: RoundedRectangle(cornerRadius: size * TrawlDesign.Radius.appIconFraction, style: .continuous)
            )
            .accessibilityHidden(true)
    }
}

struct TrawlBadge: View {
    let text: String
    let tint: Color

    var body: some View {
        Text(text)
            .font(TrawlDesign.Typography.smallLabel.weight(.semibold))
            .foregroundStyle(tint)
            .padding(.horizontal, 8)
            .padding(.vertical, 3)
            .background(tint.opacity(0.14), in: Capsule())
    }
}
