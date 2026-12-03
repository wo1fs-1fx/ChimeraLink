#!/usr/bin/env swift
//
// make-icons.swift — renders every ChimeraLink icon from code.
//
// Usage (from the repository root):
//
//     swift scripts/make-icons.swift
//
// The artwork is the ChimeraLink mark on an LED dot matrix, like Chimera Voice's icon:
// Chimera's 8-bit block icon (16 × 13 blocks, from Chimera's loader set) with its three
// triangles moved one block apart and the link node, 2 × 2 blocks of ice, lit between their
// tips (`ledMark` below, 18 × 14 blocks; the web UI draws the same blocks). The app icon puts
// it on a dark panel: Chimera's rounded square on the Apple icon grid (824/1024, corner
// radius 185.4) with a vertical gradient and a thin light rim, and dots on a grid that fills
// it up to an even gap from its rounded edge, like an inner stroke. Unlit dots are small and
// faint; lit dots are bigger and lit from the top-left to the bottom-right (mixed in linear
// light); the node glows. The colours were measured from Chimera Voice's icon.
//
// Each size is drawn for itself. From 128 px the dots are round, on a whole-pixel pitch so
// that every dot looks the same. Below that they are whole pixels: the mark in 2 × 2 blocks
// with one-pixel unlit dots between them (48 and 64 px), or solid blocks without unlit dots,
// of the mark or of a smaller block mark where the mark doesn't fit (16 to 40 px). The menu
// bar glyph is the mark in solid blocks. The PNG / ICO writers below emit no timestamps or
// other metadata: running the script twice produces byte-identical files.
//
// Outputs
//   assets/icons/AppIcon.iconset/icon_*.png       macOS app icon (Apple icon grid: 824/1024 body)
//   assets/icons/AppIcon.icns                     (iconutil -c icns of the iconset)
//   assets/icons/png/chimeralink-<n>.png          full-bleed rounded square, n = 16 … 1024
//   assets/icons/chimeralink.ico                  Windows icon (16–48 BMP, 64–256 PNG)
//   internal/tray/icons/tray.ico, tray.png        Windows / Linux tray icon: the full-bleed icon
//                                                 drawn for each size; the Linux PNG is the 16 px
//                                                 one at 4x, so panels that show it at 16 or 32 px
//                                                 get whole pixels
//   internal/platform/icons/chimeralink-256.png   icon embedded in the Go core (Linux desktop)
//   web/static/favicon.png                        web UI favicon (128 px)
//   macos/Resources/MenuBarIcon.png, @2x          menu bar template glyph (18 / 36 px)

import AppKit
import Foundation

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data("make-icons: \(message)\n".utf8))
    exit(1)
}

// MARK: - Colour

let sRGBSpace = CGColorSpace(name: CGColorSpace.sRGB)!

func srgb(_ hex: UInt32, _ alpha: CGFloat = 1) -> CGColor {
    CGColor(
        srgbRed: CGFloat((hex >> 16) & 0xFF) / 255,
        green: CGFloat((hex >> 8) & 0xFF) / 255,
        blue: CGFloat(hex & 0xFF) / 255,
        alpha: alpha)
}

func gradient(_ stops: [(CGFloat, UInt32)]) -> CGGradient {
    CGGradient(colorsSpace: sRGBSpace, colors: stops.map { srgb($0.1) } as CFArray, locations: stops.map { $0.0 })!
}

func mix(_ a: Double, _ b: Double, _ t: Double) -> Double { a + (b - a) * t }

/// An sRGB component (0 … 255) in linear light (0 … 1), and back.
func linearLight(_ v: Double) -> Double {
    let c = v / 255
    return c <= 0.04045 ? c / 12.92 : pow((c + 0.055) / 1.055, 2.4)
}
func encodedSRGB(_ l: Double) -> Double {
    let c = l <= 0.0031308 ? l * 12.92 : 1.055 * pow(l, 1 / 2.4) - 0.055
    return min(255, max(0, c * 255))
}

/// An sRGB colour with components in 0…255.
struct RGB {
    var r: Double, g: Double, b: Double
    init(_ r: Double, _ g: Double, _ b: Double) { self.r = r; self.g = g; self.b = b }
    init(hex: UInt32) { self.init(Double((hex >> 16) & 0xFF), Double((hex >> 8) & 0xFF), Double(hex & 0xFF)) }
    /// Mixed with `o` in linear light, as light mixes.
    func mixedInLight(_ o: RGB, _ t: Double) -> RGB {
        func m(_ a: Double, _ b: Double) -> Double { encodedSRGB(mix(linearLight(a), linearLight(b), t)) }
        return RGB(m(r, o.r), m(g, o.g), m(b, o.b))
    }
    func cg(_ alpha: Double = 1) -> CGColor { CGColor(srgbRed: r / 255, green: g / 255, blue: b / 255, alpha: alpha) }
}

/// The LED panel, measured from Chimera Voice's icon: the tile's vertical gradient and its
/// thin light rim, the unlit dots, the light across the lit dots (from the mark's top-left
/// block to its bottom-right one, along `ledLightDirection` in blocks) and the ice of the node.
let ledTile = gradient([(0, 0x2C3137), (1, 0x14171A)])
let ledRim = srgb(0x3F464D)
let ledUnlit = RGB(hex: 0x30353B)
let ledLitFrom = RGB(hex: 0xE6E8EB)
let ledLitTo = RGB(hex: 0x898E93)
let ledLightDirection = (x: 0.630, y: 0.777)
let ledIce = RGB(hex: 0x8ECDE6)
/// Dot diameters, as fractions of the pitch: lit dots are bigger than unlit ones.
let ledLitDot = 0.78
let ledUnlitDot = 0.5
/// The node's glow: its dots blurred by this many pitches, behind them.
let ledGlow = 0.9

// MARK: - Bitmaps

/// A rendered image: straight (non-premultiplied) 8-bit RGBA, top row first.
struct Bitmap {
    let width: Int
    let height: Int
    var pixels: [UInt8]

    func alpha(_ x: Int, _ y: Int) -> UInt8 { pixels[(y * width + x) * 4 + 3] }
}

/// Renders `draw` into a width × height sRGB bitmap. The context is flipped so that the
/// artwork is described with a top-left origin and y growing downwards (one unit = one
/// pixel); its backing store therefore holds the top row first. Note that shadow offsets are
/// not affected by the flip: a negative height still moves a shadow down.
func render(_ width: Int, _ height: Int, _ draw: (CGContext) -> Void) -> Bitmap {
    guard
        let ctx = CGContext(
            data: nil, width: width, height: height, bitsPerComponent: 8,
            bytesPerRow: width * 4, space: sRGBSpace,
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
    else { fail("cannot create a \(width)x\(height) bitmap context") }
    ctx.interpolationQuality = .high
    ctx.setShouldAntialias(true)
    ctx.translateBy(x: 0, y: CGFloat(height))
    ctx.scaleBy(x: 1, y: -1)
    draw(ctx)
    guard let data = ctx.data else { fail("bitmap context has no backing store") }
    let count = width * height * 4
    let src = data.bindMemory(to: UInt8.self, capacity: count)
    var pixels = [UInt8](repeating: 0, count: count)
    for i in stride(from: 0, to: count, by: 4) {
        let a = Int(src[i + 3])
        guard a > 0 else { continue }  // fully transparent pixels stay (0, 0, 0, 0)
        for c in 0..<3 { pixels[i + c] = UInt8(min(255, (Int(src[i + c]) * 255 + a / 2) / a)) }
        pixels[i + 3] = UInt8(a)
    }
    return Bitmap(width: width, height: height, pixels: pixels)
}

/// The bitmap scaled up `factor` times, each pixel becoming a block of `factor` × `factor`.
func blownUp(_ b: Bitmap, _ factor: Int) -> Bitmap {
    let w = b.width * factor, h = b.height * factor
    var pixels = [UInt8](repeating: 0, count: w * h * 4)
    for y in 0..<h {
        for x in 0..<w {
            let s = ((y / factor) * b.width + x / factor) * 4, d = (y * w + x) * 4
            for c in 0..<4 { pixels[d + c] = b.pixels[s + c] }
        }
    }
    return Bitmap(width: w, height: h, pixels: pixels)
}

// MARK: - PNG encoder

extension Data {
    mutating func appendBE32(_ v: UInt32) { append(contentsOf: [UInt8(v >> 24), UInt8((v >> 16) & 0xFF), UInt8((v >> 8) & 0xFF), UInt8(v & 0xFF)]) }
    mutating func appendLE32(_ v: UInt32) { append(contentsOf: [UInt8(v & 0xFF), UInt8((v >> 8) & 0xFF), UInt8((v >> 16) & 0xFF), UInt8(v >> 24)]) }
    mutating func appendLE16(_ v: UInt16) { append(contentsOf: [UInt8(v & 0xFF), UInt8(v >> 8)]) }
}

enum PNG {
    static let crcTable: [UInt32] = (0..<256).map { n -> UInt32 in
        var c = UInt32(n)
        for _ in 0..<8 { c = (c & 1) != 0 ? 0xEDB8_8320 ^ (c >> 1) : c >> 1 }
        return c
    }

    static func crc32(_ bytes: Data) -> UInt32 {
        var c: UInt32 = 0xFFFF_FFFF
        for b in bytes { c = crcTable[Int((c ^ UInt32(b)) & 0xFF)] ^ (c >> 8) }
        return c ^ 0xFFFF_FFFF
    }

    static func adler32(_ bytes: [UInt8]) -> UInt32 {
        var a: UInt32 = 1
        var b: UInt32 = 0
        var i = 0
        while i < bytes.count {  // process in chunks small enough to never overflow
            let end = Swift.min(i + 5552, bytes.count)
            while i < end {
                a += UInt32(bytes[i])
                b += a
                i += 1
            }
            a %= 65521
            b %= 65521
        }
        return (b << 16) | a
    }

    static func chunk(_ type: String, _ body: Data) -> Data {
        var typed = Data(type.utf8)
        typed.append(body)
        var out = Data()
        out.appendBE32(UInt32(body.count))
        out.append(typed)
        out.appendBE32(crc32(typed))
        return out
    }

    /// Applies PNG row filters, choosing per row the filter with the smallest sum of
    /// absolute (signed) residuals — the heuristic recommended by the PNG spec.
    static func filtered(_ bmp: Bitmap) -> [UInt8] {
        let stride = bmp.width * 4
        var out = [UInt8](repeating: 0, count: (stride + 1) * bmp.height)
        var candidates = [[UInt8]](repeating: [UInt8](repeating: 0, count: stride), count: 5)
        let zero = [UInt8](repeating: 0, count: stride)
        bmp.pixels.withUnsafeBufferPointer { px in
            for y in 0..<bmp.height {
                let row = y * stride
                let prev = y > 0 ? (y - 1) * stride : -1
                for f in 0..<5 {
                    candidates[f].withUnsafeMutableBufferPointer { dst in
                        for i in 0..<stride {
                            let x = Int(px[row + i])
                            let a = i >= 4 ? Int(px[row + i - 4]) : 0
                            let b = prev >= 0 ? Int(px[prev + i]) : Int(zero[i])
                            let c = (i >= 4 && prev >= 0) ? Int(px[prev + i - 4]) : 0
                            let predicted: Int
                            switch f {
                            case 0: predicted = 0
                            case 1: predicted = a
                            case 2: predicted = b
                            case 3: predicted = (a + b) / 2
                            default:
                                let p = a + b - c
                                let pa = abs(p - a), pb = abs(p - b), pc = abs(p - c)
                                predicted = (pa <= pb && pa <= pc) ? a : (pb <= pc ? b : c)
                            }
                            dst[i] = UInt8(truncatingIfNeeded: x - predicted)
                        }
                    }
                }
                var best = 0
                var bestScore = Int.max
                for f in 0..<5 {
                    var score = 0
                    for v in candidates[f] { score += v < 128 ? Int(v) : 256 - Int(v) }
                    if score < bestScore {
                        bestScore = score
                        best = f
                    }
                }
                let base = y * (stride + 1)
                out[base] = UInt8(best)
                for i in 0..<stride { out[base + 1 + i] = candidates[best][i] }
            }
        }
        return out
    }

    static func zlib(_ raw: [UInt8]) -> Data {
        guard let deflated = try? (Data(raw) as NSData).compressed(using: .zlib) as Data else {
            fail("deflate failed")
        }
        var out = Data([0x78, 0x9C])  // zlib header: deflate, 32 KiB window
        out.append(deflated)
        out.appendBE32(adler32(raw))
        return out
    }

    /// Encodes an RGBA bitmap as a minimal PNG (IHDR, sRGB, IDAT, IEND).
    static func encode(_ bmp: Bitmap) -> Data {
        var out = Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A])
        var ihdr = Data()
        ihdr.appendBE32(UInt32(bmp.width))
        ihdr.appendBE32(UInt32(bmp.height))
        ihdr.append(contentsOf: [8, 6, 0, 0, 0])  // 8-bit RGBA, deflate, adaptive filters, no interlace
        out.append(chunk("IHDR", ihdr))
        out.append(chunk("sRGB", Data([0])))  // perceptual rendering intent
        out.append(chunk("IDAT", zlib(filtered(bmp))))
        out.append(chunk("IEND", Data()))
        return out
    }
}

// MARK: - ICO encoder

enum ICO {
    /// 32-bit BGRA DIB (bottom-up) followed by the 1-bit AND mask (1 = transparent).
    static func dib(_ bmp: Bitmap) -> Data {
        let w = bmp.width, h = bmp.height
        let maskRowBytes = ((w + 31) / 32) * 4
        var d = Data()
        d.appendLE32(40)  // BITMAPINFOHEADER
        d.appendLE32(UInt32(w))
        d.appendLE32(UInt32(h * 2))  // XOR bitmap + AND mask
        d.appendLE16(1)
        d.appendLE16(32)
        d.appendLE32(0)  // BI_RGB
        d.appendLE32(UInt32(w * h * 4 + maskRowBytes * h))
        for _ in 0..<4 { d.appendLE32(0) }
        for y in stride(from: h - 1, through: 0, by: -1) {
            for x in 0..<w {
                let i = (y * w + x) * 4
                d.append(contentsOf: [bmp.pixels[i + 2], bmp.pixels[i + 1], bmp.pixels[i], bmp.pixels[i + 3]])
            }
        }
        for y in stride(from: h - 1, through: 0, by: -1) {
            var row = [UInt8](repeating: 0, count: maskRowBytes)
            for x in 0..<w where bmp.alpha(x, y) == 0 { row[x / 8] |= 0x80 >> UInt8(x % 8) }
            d.append(contentsOf: row)
        }
        return d
    }

    /// Builds an .ico; images up to `bmpUpTo` pixels are stored as DIBs, larger as PNG.
    static func encode(_ images: [Bitmap], bmpUpTo: Int) -> Data {
        let payloads = images.map { $0.width <= bmpUpTo ? dib($0) : PNG.encode($0) }
        var out = Data()
        out.appendLE16(0)
        out.appendLE16(1)  // icon
        out.appendLE16(UInt16(images.count))
        var offset = 6 + 16 * images.count
        for (img, payload) in zip(images, payloads) {
            out.append(UInt8(img.width >= 256 ? 0 : img.width))
            out.append(UInt8(img.height >= 256 ? 0 : img.height))
            out.append(0)  // palette size
            out.append(0)  // reserved
            out.appendLE16(1)  // planes
            out.appendLE16(32)  // bits per pixel
            out.appendLE32(UInt32(payload.count))
            out.appendLE32(UInt32(offset))
            offset += payload.count
        }
        for payload in payloads { out.append(payload) }
        return out
    }
}


// MARK: - The mark in blocks

/// A mark drawn in blocks, one string per row: # a block of one of Chimera's triangles, o a
/// block of the link node, . an empty block.
struct BlockMark {
    struct Block {
        let x: Int, y: Int
        let node: Bool
        /// Where the block sits in the light across the mark: 0 at the top-left, 1 at the
        /// bottom-right.
        let light: Double
        var colour: RGB { node ? ledIce : ledLitFrom.mixedInLight(ledLitTo, light) }
    }

    let width: Int
    let height: Int
    let blocks: [Block]

    init(_ rows: [String]) {
        height = rows.count
        width = rows.first?.count ?? 0
        var cells: [(Int, Int, Bool)] = []
        for (y, row) in rows.enumerated() {
            guard row.count == width else { fail("block mark rows differ in length: \(row)") }
            for (x, ch) in row.enumerated() {
                switch ch {
                case "#": cells.append((x, y, false))
                case "o": cells.append((x, y, true))
                case ".": break
                default: fail("bad block mark character \(ch)")
                }
            }
        }
        func along(_ x: Int, _ y: Int) -> Double { ledLightDirection.x * (Double(x) + 0.5) + ledLightDirection.y * (Double(y) + 0.5) }
        let lit = cells.filter { !$0.2 }.map { along($0.0, $0.1) }
        guard let lo = lit.min(), let hi = lit.max(), hi > lo else { fail("block mark without triangles") }
        blocks = cells.map { Block(x: $0.0, y: $0.1, node: $0.2, light: (along($0.0, $0.1) - lo) / (hi - lo)) }
    }

    func has(_ x: Int, _ y: Int) -> Bool { blocks.contains { $0.x == x && $0.y == y } }
}

/// The ChimeraLink mark: Chimera's 8-bit block icon (16 × 13, as in Chimera Voice) with the
/// top triangle moved up one block, the side triangles one block out, and the link node lit
/// between the three tips. The web UI draws the same blocks (MARK_ROWS in web/static/lib.js);
/// keep the two in step.
let ledMark = BlockMark([
    "......######......",
    ".....########.....",
    ".....########.....",
    "......######......",
    "......######......",
    ".......####.......",
    ".##.....##.....##.",
    "#####........#####",
    "######..oo..######",
    "#######.oo.#######",
    "#######....#######",
    "######......######",
    "#####........#####",
    ".##............##.",
])

/// Smaller marks for the smallest sizes, drawn block for block (each triangle keeps the same
/// number of blocks as the other two).
let ledMark14 = BlockMark([
    ".....####.....",
    "....######....",
    "....######....",
    ".....####.....",
    "......##......",
    ".##........##.",
    "####..oo..####",
    "#####.oo.#####",
    "#####....#####",
    "####......####",
    ".##........##.",
])
let ledMark12 = BlockMark([
    "...######...",
    "....####....",
    ".....##.....",
    ".##......##.",
    "###..oo..###",
    "####.oo.####",
    "###......###",
    ".##......##.",
])
let ledMark10 = BlockMark([
    "...####...",
    "...####...",
    "....##....",
    "##......##",
    "###.oo.###",
    "###.oo.###",
    "##......##",
])

// MARK: - Drawing

/// The panel the mark sits in, in dots: 2 around the mark on each side. Its pitch sets the
/// grid; the unlit dots carry on from it to the tile's edge (see inField).
let panelCols = ledMark.width + 4
let panelRows = ledMark.height + 4

/// How the mark is drawn on a body of a given size.
enum Look {
    /// The LED panel with round dots, `pitch` whole pixels apart.
    case dots(pitch: Int)
    /// The panel in whole pixels: the mark in `scale` × `scale` blocks and the unlit dots as
    /// single pixels, `scale` pixels apart, between them and on to the tile's edge.
    case pixelPanel(scale: Int)
    /// Only the mark (or a smaller one), in solid `scale` × `scale` blocks.
    case blocks(BlockMark, scale: Int)
}

/// The unlit dots fill the tile up to this gap from its edge (a fraction of the tile's width),
/// all round and round the corners too, like an inner stroke.
let ledEdgeGap = 0.059

/// Whether the dot whose square (`cell` pixels wide) is centred at `p` belongs to the tile
/// `rect` (corner radius `radius`): its square lies inside the rounded square that is
/// concentric with the tile, `ledEdgeGap` in from its edge (a pixel of slack, so that rounding
/// doesn't drop a whole row).
func inField(_ p: CGPoint, cell: Double, tile rect: CGRect, radius: Double) -> Bool {
    let gap = Double(rect.width) * ledEdgeGap
    return fits(p, 0, in: rect.insetBy(dx: gap, dy: gap), radius: max(0, radius - gap), margin: cell / 2 - 1)
}

/// Whether a dot of diameter `d` at `p` lies inside the rounded square `rect` (corner radius
/// `radius`), `margin` pixels clear of its edge.
func fits(_ p: CGPoint, _ d: Double, in rect: CGRect, radius: Double, margin: Double) -> Bool {
    let r = d / 2 + margin
    let minX = Double(rect.minX), maxX = Double(rect.maxX), minY = Double(rect.minY), maxY = Double(rect.maxY)
    guard p.x - r >= minX, p.x + r <= maxX, p.y - r >= minY, p.y + r <= maxY else { return false }
    // In a corner, the dot must be inside the corner's circle.
    let cx = min(max(p.x, minX + radius), maxX - radius)
    let cy = min(max(p.y, minY + radius), maxY - radius)
    let dx = p.x - cx, dy = p.y - cy
    return (dx * dx + dy * dy).squareRoot() + r <= radius
}

/// Draws the tile: the rounded square with the panel's vertical gradient and its rim.
func drawTile(_ ctx: CGContext, _ rect: CGRect, radius: CGFloat) {
    let shape = CGPath(roundedRect: rect, cornerWidth: radius, cornerHeight: radius, transform: nil)
    ctx.saveGState()
    ctx.addPath(shape)
    ctx.clip()
    ctx.drawLinearGradient(ledTile, start: CGPoint(x: rect.midX, y: rect.minY), end: CGPoint(x: rect.midX, y: rect.maxY),
                           options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
    // The rim: 3 px at 1024 px, never less than half a pixel (only its inner half shows).
    ctx.addPath(shape)
    ctx.setStrokeColor(ledRim)
    ctx.setLineWidth(2 * max(0.5, rect.width * 3 / 824))
    ctx.strokePath()
    ctx.restoreGState()
}

/// Draws the mark on the tile `rect` (corner radius `radius`) the way `look` says, centred.
func drawMark(_ ctx: CGContext, _ rect: CGRect, radius: Double, _ look: Look) {
    switch look {
    case .dots(let pitch):
        let p = Double(pitch)
        // The grid on whole pixels, so every dot looks the same.
        let ox = (Double(rect.midX) - Double(panelCols) * p / 2).rounded()
        let oy = (Double(rect.midY) - Double(panelRows) * p / 2).rounded()
        func centre(_ c: Int, _ r: Int) -> CGPoint { CGPoint(x: ox + (Double(c) + 0.5) * p, y: oy + (Double(r) + 0.5) * p) }
        func dot(_ c: CGPoint, _ d: Double) -> CGRect { CGRect(x: c.x - d / 2, y: c.y - d / 2, width: d, height: d) }
        // The unlit dots: the panel's grid carried on to the tile's edge (see inField).
        ctx.setFillColor(ledUnlit.cg())
        let reach = Int((Double(rect.width) / 2 / p).rounded(.up))
        for r in (panelRows / 2 - reach)..<(panelRows / 2 + reach) {
            for c in (panelCols / 2 - reach)..<(panelCols / 2 + reach) where !ledMark.has(c - 2, r - 2) {
                let at = centre(c, r)
                if inField(at, cell: p, tile: rect, radius: radius) { ctx.fillEllipse(in: dot(at, ledUnlitDot * p)) }
            }
        }
        for b in ledMark.blocks where !b.node {
            ctx.setFillColor(b.colour.cg())
            ctx.fillEllipse(in: dot(centre(b.x + 2, b.y + 2), ledLitDot * p))
        }
        // The node: its dots, with their glow (the dots blurred) behind them.
        let node = ledMark.blocks.filter(\.node).map { dot(centre($0.x + 2, $0.y + 2), ledLitDot * p) }
        ctx.saveGState()
        ctx.setShadow(offset: .zero, blur: ledGlow * p, color: ledIce.cg())
        ctx.beginTransparencyLayer(auxiliaryInfo: nil)
        ctx.setFillColor(ledIce.cg())
        for d in node { ctx.fillEllipse(in: d) }
        ctx.endTransparencyLayer()
        ctx.restoreGState()

    case .pixelPanel(let scale):
        let ox = Int((Double(rect.midX) - Double(panelCols * scale) / 2).rounded())
        let oy = Int((Double(rect.midY) - Double(panelRows * scale) / 2).rounded())
        ctx.setFillColor(ledUnlit.cg())
        let reach = Int((Double(rect.width) / 2 / Double(scale)).rounded(.up))
        for r in (panelRows / 2 - reach)..<(panelRows / 2 + reach) {
            for c in (panelCols / 2 - reach)..<(panelCols / 2 + reach) where !ledMark.has(c - 2, r - 2) {
                // A single pixel in the middle of the dot's square (its top-left for even scales).
                let x = ox + c * scale + (scale - 1) / 2, y = oy + r * scale + (scale - 1) / 2
                let square = CGPoint(x: Double(ox + c * scale) + Double(scale) / 2, y: Double(oy + r * scale) + Double(scale) / 2)
                if inField(square, cell: Double(scale), tile: rect, radius: radius) {
                    ctx.fill(CGRect(x: x, y: y, width: 1, height: 1))
                }
            }
        }
        drawBlocks(ctx, ledMark, x: ox + 2 * scale, y: oy + 2 * scale, scale: scale)

    case .blocks(let mark, let scale):
        let x = Int((Double(rect.midX) - Double(mark.width * scale) / 2).rounded(.down))
        let y = Int((Double(rect.midY) - Double(mark.height * scale) / 2).rounded(.down))
        drawBlocks(ctx, mark, x: x, y: y, scale: scale)
    }
}

/// Draws the blocks of `mark` as solid squares of `scale` pixels, its top-left at (`x`, `y`),
/// in the mark's colours, or all in `colour`.
func drawBlocks(_ ctx: CGContext, _ mark: BlockMark, x: Int, y: Int, scale: Int, colour: CGColor? = nil) {
    for b in mark.blocks {
        ctx.setFillColor(colour ?? b.colour.cg())
        ctx.fill(CGRect(x: x + b.x * scale, y: y + b.y * scale, width: scale, height: scale))
    }
}

/// The round dots' pitch on a body `body` pixels wide: the panel is 720/824 of it (as in
/// Chimera Voice's icon), on whole pixels.
func dotPitch(_ body: Double) -> Int { Int((body * 720 / 824 / Double(panelCols)).rounded()) }

// MARK: - Icon variants

/// macOS app icon: Chimera's rounded square on Apple's grid (824/1024, centred, corner
/// radius 185.4) with its drop shadow, the tile and the mark.
func macAppIcon(_ size: Int) -> Bitmap {
    render(size, size) { ctx in
        let s = CGFloat(size)
        let bodySize = s * 824 / 1024
        let rect = CGRect(x: (s - bodySize) / 2, y: (s - bodySize) / 2, width: bodySize, height: bodySize)
        let radius = bodySize * 185.4 / 824
        let shape = CGPath(roundedRect: rect, cornerWidth: radius, cornerHeight: radius, transform: nil)
        ctx.saveGState()
        ctx.setShadow(offset: CGSize(width: 0, height: -s * 12.5 / 1024), blur: s * 29 / 1024, color: srgb(0x000000, 0.45))
        ctx.addPath(shape)
        ctx.setFillColor(srgb(0x14171A))
        ctx.fillPath()
        ctx.restoreGState()
        drawTile(ctx, rect, radius: radius)
        let look: Look
        switch size {
        case ..<17: look = .blocks(ledMark10, scale: 1)
        case ..<48: look = .blocks(ledMark, scale: 1)
        case ..<128: look = .pixelPanel(scale: 2)
        default: look = .dots(pitch: dotPitch(Double(bodySize)))
        }
        drawMark(ctx, rect, radius: Double(radius), look)
    }
}

/// Full-bleed rounded square (Chimera's 22.5 % corner radius) for Windows, Linux, the tray
/// and the web.
func fullBleedIcon(_ size: Int) -> Bitmap {
    render(size, size) { ctx in
        let s = CGFloat(size)
        let rect = CGRect(x: 0, y: 0, width: s, height: s)
        let radius = s * 185.4 / 824
        drawTile(ctx, rect, radius: radius)
        let look: Look
        switch size {
        case ..<17: look = .blocks(ledMark12, scale: 1)
        case ..<21: look = .blocks(ledMark14, scale: 1)
        case ..<36: look = .blocks(ledMark, scale: 1)
        case ..<44: look = .blocks(ledMark14, scale: 2)
        case ..<128: look = .pixelPanel(scale: 2)
        default: look = .dots(pitch: dotPitch(Double(s)))
        }
        drawMark(ctx, rect, radius: Double(radius), look)
    }
}

/// Menu bar template glyph (black + alpha; macOS tints it): the mark in solid blocks, one
/// pixel a block at 1x and two at 2x, so it is 18 × 14 pt at both. `scale` is 1 or 2.
func menuBarIcon(scale: Int) -> Bitmap {
    let px = 18 * scale
    return render(px, px) { ctx in
        drawBlocks(ctx, ledMark, x: 0, y: 2 * scale, scale: scale, colour: srgb(0x000000))
    }
}

// MARK: - Output

let root = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
for marker in ["go.mod", "macos", "internal/tray"] where !FileManager.default.fileExists(atPath: root.appendingPathComponent(marker).path) {
    fail("run this script from the ChimeraLink repository root (missing \(marker))")
}

func write(_ data: Data, _ relativePath: String) {
    let url = root.appendingPathComponent(relativePath)
    do {
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try data.write(to: url, options: .atomic)
    } catch {
        fail("cannot write \(relativePath): \(error.localizedDescription)")
    }
    print("wrote \(relativePath) (\(data.count) bytes)")
}

func recreateDirectory(_ relativePath: String) {
    let url = root.appendingPathComponent(relativePath)
    try? FileManager.default.removeItem(at: url)
    do { try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true) } catch {
        fail("cannot create \(relativePath): \(error.localizedDescription)")
    }
}

// Cache renders: several outputs share sizes.
var macCache: [Int: Bitmap] = [:]
var bleedCache: [Int: Bitmap] = [:]
func mac(_ size: Int) -> Bitmap {
    if let b = macCache[size] { return b }
    let b = macAppIcon(size)
    macCache[size] = b
    return b
}
func bleed(_ size: Int) -> Bitmap {
    if let b = bleedCache[size] { return b }
    let b = fullBleedIcon(size)
    bleedCache[size] = b
    return b
}

// 1. macOS app icon.
let iconset = "assets/icons/AppIcon.iconset"
recreateDirectory(iconset)
for base in [16, 32, 128, 256, 512] {
    write(PNG.encode(mac(base)), "\(iconset)/icon_\(base)x\(base).png")
    write(PNG.encode(mac(base * 2)), "\(iconset)/icon_\(base)x\(base)@2x.png")
}
let iconutil = Process()
iconutil.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
iconutil.arguments = ["-c", "icns", root.appendingPathComponent(iconset).path,
                      "-o", root.appendingPathComponent("assets/icons/AppIcon.icns").path]
do { try iconutil.run() } catch { fail("cannot run iconutil: \(error.localizedDescription)") }
iconutil.waitUntilExit()
guard iconutil.terminationStatus == 0 else { fail("iconutil failed with status \(iconutil.terminationStatus)") }
print("wrote assets/icons/AppIcon.icns")

// 2. Full-bleed icons for Windows, Linux and the web UI.
recreateDirectory("assets/icons/png")
for size in [16, 24, 32, 48, 64, 128, 256, 512, 1024] {
    write(PNG.encode(bleed(size)), "assets/icons/png/chimeralink-\(size).png")
}
write(ICO.encode([16, 24, 32, 48, 64, 128, 256].map(bleed), bmpUpTo: 48), "assets/icons/chimeralink.ico")
write(PNG.encode(bleed(256)), "internal/platform/icons/chimeralink-256.png")
write(PNG.encode(bleed(128)), "web/static/favicon.png")

// 3. Tray icons: every Windows size drawn for itself (16 px at 100 % … 64 px at 400 %); the
//    Linux PNG is the 16 px icon at 4x, whole pixels for panels that show it at 16 or 32 px.
write(ICO.encode([16, 20, 24, 32, 40, 48, 64].map(bleed), bmpUpTo: 48), "internal/tray/icons/tray.ico")
write(PNG.encode(blownUp(bleed(16), 4)), "internal/tray/icons/tray.png")

// 4. Menu bar template glyph.
write(PNG.encode(menuBarIcon(scale: 1)), "macos/Resources/MenuBarIcon.png")
write(PNG.encode(menuBarIcon(scale: 2)), "macos/Resources/MenuBarIcon@2x.png")
