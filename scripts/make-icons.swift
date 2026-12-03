#!/usr/bin/env swift
//
// make-icons.swift — renders every ChimeraLink icon from code.
//
// Usage (from the repository root):
//
//     swift scripts/make-icons.swift
//
// The artwork is the ChimeraLink mark: Chimera's three rounded triangles pointing inward
// plus the ice "link node" between their tips (the geometry the web UI draws inline:
// viewBox 90 130 820 620, triangles stroked 133 wide with round joins, node r 36 at
// 499.5,540.5). The app icon puts it on Chimera's machined-graphite body, with the
// materials of Chimera's own app icon: rounded square on the Apple icon grid (824/1024,
// corner radius 185.4), radial graphite gradient, centre-lit brushed metal with a bevelled
// rim, a dark side wall and a soft lift shadow.
//
// Everything is drawn at each exact pixel size: CoreGraphics renders the body, its gradient
// and the shadows; a small per-pixel shader renders the metal and the node from their signed
// distance fields (supersampled), so every size gets exact edges. Below about 160 px the mark
// is opened up a little (the triangles move apart and the node grows) so the ice node stays
// visible; at 16 and 18 px it is drawn pixel by pixel instead ("Pixel marks"). The menu bar
// glyph and the tray icons get their own drawings. The PNG / ICO writers below emit no
// timestamps or other metadata: running the script twice produces byte-identical files.
//
// Outputs
//   assets/icons/AppIcon.iconset/icon_*.png       macOS app icon (Apple icon grid: 824/1024 body)
//   assets/icons/AppIcon.icns                     (iconutil -c icns of the iconset)
//   assets/icons/png/chimeralink-<n>.png          full-bleed rounded square, n = 16 … 1024
//   assets/icons/chimeralink.ico                  Windows icon (16–48 BMP, 64–256 PNG)
//   internal/tray/icons/tray.ico, tray.png        Windows / Linux tray icon: the mark alone, in
//                                                 colour, outlined for light and dark panels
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

/// A straight (not premultiplied) colour with components in 0…255.
struct RGB {
    var r: Double, g: Double, b: Double
    init(_ r: Double, _ g: Double, _ b: Double) { self.r = r; self.g = g; self.b = b }
    init(hex: UInt32) { self.init(Double((hex >> 16) & 0xFF), Double((hex >> 8) & 0xFF), Double(hex & 0xFF)) }
    static func grey(_ v: Double) -> RGB { RGB(v, v, v + 1.5) }  // Chimera's metal is a hair cool
    func mixed(_ o: RGB, _ t: Double) -> RGB { RGB(r + (o.r - r) * t, g + (o.g - g) * t, b + (o.b - b) * t) }
}

/// Premultiplied colour with components in 0…1, as the shader returns it.
struct Premul {
    var r = 0.0, g = 0.0, b = 0.0, a = 0.0
    init() {}
    init(_ c: RGB, _ alpha: Double) {
        r = c.r / 255 * alpha
        g = c.g / 255 * alpha
        b = c.b / 255 * alpha
        a = alpha
    }
    /// self drawn over `under` (source-over).
    func over(_ under: Premul) -> Premul {
        var o = Premul()
        let k = 1 - a
        o.r = r + under.r * k
        o.g = g + under.g * k
        o.b = b + under.b * k
        o.a = a + under.a * k
        return o
    }
}

/// Chimera's graphite: the radial gradient of its app icon body, measured from the centre
/// outwards (fractions of 0.643 × the body size).
let graphiteBody = gradient([
    (0, 0x24282C), (0.166, 0x23272A), (0.242, 0x22262A), (0.321, 0x212529), (0.392, 0x202427),
    (0.472, 0x1F2226), (0.585, 0x1D2023), (0.708, 0x1A1D20), (0.757, 0x191C1F), (0.832, 0x171A1C),
    (0.872, 0x16191B), (0.930, 0x141719), (1, 0x121517),
])

/// The tray icon's outline (Chimera's --panel-2), around the triangles and the node alike so
/// the node never gets a coloured halo.
let trayOutline = RGB(hex: 0x262A2F)

/// The ice node: DESIGN "The mark" (#d8f2fb 0, #93d4ee .55, #5d9fbb 1 along its diagonal).
let iceStops: [(Double, RGB)] = [(0, RGB(hex: 0xD8F2FB)), (0.55, RGB(hex: 0x93D4EE)), (1, RGB(hex: 0x5D9FBB))]

/// Brightness of the metal face against the distance from the light's centre (mark units,
/// vertical distances × 0.9): bright in the middle of the mark, darker at the triangles'
/// outer bases. Measured from Chimera's app icon.
let faceTable: [(Double, Double)] = [
    (0, 192), (41, 190), (68, 186), (95, 181), (123, 172), (150, 166), (177, 163), (205, 161),
    (232, 159), (259, 155), (286, 151), (314, 145.5), (341, 139), (368, 132), (396, 127), (423, 125), (480, 121),
]
/// Banding of the brushed faces, also measured from Chimera's icon: the side triangles are
/// darker along their own axis and brighter towards their upper and lower edges (against
/// the distance from the axis, y = 556.5); the top triangle is a little brighter along its
/// axis and darker towards its corners (against the distance from x = 499.5).
let sideBand: [(Double, Double)] = [(0, -8.5), (10, -8.3), (30, -4.4), (50, -0.6), (70, 2.2), (90, 4.5), (110, 6.0), (130, 7.2), (150, 8.4), (170, 9.0)]
let topBand: [(Double, Double)] = [(0, 1.6), (40, 1.4), (65, 1.3), (87, 0.8), (112, -2.4), (137, -6.5), (162, -7.7), (190, -8)]
/// Brightness of the rim's outer lip against the vertical component of the edge's outward
/// normal (−1 facing up … 1 facing down): the light comes from above.
let lipTable: [(Double, Double)] = [(-1, 228), (-0.85, 236), (-0.5, 226), (0, 168), (0.5, 108), (0.87, 150), (1, 160)]

// MARK: - Maths

func clamp01(_ v: Double) -> Double { min(1, max(0, v)) }
func mix(_ a: Double, _ b: Double, _ t: Double) -> Double { a + (b - a) * t }
func smoothstep(_ e0: Double, _ e1: Double, _ x: Double) -> Double {
    let t = clamp01((x - e0) / (e1 - e0))
    return t * t * (3 - 2 * t)
}

/// Piecewise-linear lookup in a table sorted by x (clamped at both ends).
func lookup(_ table: [(Double, Double)], _ x: Double) -> Double {
    if x <= table[0].0 { return table[0].1 }
    for i in 1..<table.count where x <= table[i].0 {
        let (x0, y0) = table[i - 1], (x1, y1) = table[i]
        return y0 + (y1 - y0) * (x - x0) / (x1 - x0)
    }
    return table[table.count - 1].1
}

struct Pt {
    var x: Double, y: Double
    init(_ x: Double, _ y: Double) { self.x = x; self.y = y }
    static func + (a: Pt, b: Pt) -> Pt { Pt(a.x + b.x, a.y + b.y) }
    static func - (a: Pt, b: Pt) -> Pt { Pt(a.x - b.x, a.y - b.y) }
    static func * (a: Pt, k: Double) -> Pt { Pt(a.x * k, a.y * k) }
    func dot(_ o: Pt) -> Double { x * o.x + y * o.y }
    var length: Double { (x * x + y * y).squareRoot() }
    var cg: CGPoint { CGPoint(x: x, y: y) }
}

/// Deterministic hash of a lattice point to [0, 1).
func hash01(_ i: Int, _ j: Int) -> Double {
    var h = UInt64(bitPattern: Int64(i)) &* 0x9E37_79B9_7F4A_7C15 ^ UInt64(bitPattern: Int64(j)) &* 0xC2B2_AE3D_27D4_EB4F
    h ^= h >> 31
    h = h &* 0xD6E8_FEB8_6659_FD93
    h ^= h >> 32
    return Double(h >> 11) / 9_007_199_254_740_992
}

/// Smooth value noise in [0, 1).
func valueNoise(_ x: Double, _ y: Double) -> Double {
    let fx = x.rounded(.down), fy = y.rounded(.down)
    let i = Int(fx), j = Int(fy)
    let u = smoothstep(0, 1, x - fx), v = smoothstep(0, 1, y - fy)
    let top = mix(hash01(i, j), hash01(i + 1, j), u)
    let bottom = mix(hash01(i, j + 1), hash01(i + 1, j + 1), u)
    return mix(top, bottom, v)
}

/// Horizontal brushing of the metal: streaks that change quickly from row to row and
/// slowly along them (mark units; about ±3 levels of brightness).
func brushing(_ q: Pt) -> Double {
    2.0 * (valueNoise(q.x / 260, q.y / 2.6) - 0.5)
        + 2.2 * (valueNoise(q.x / 180 + 17.3, q.y / 8.5) - 0.5)
        + 2.6 * (valueNoise(q.x / 120 + 41.7, q.y / 23) - 0.5)
}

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
/// pixel); its backing store therefore holds the top row first, which `composite` relies
/// on. Note that shadow offsets are not affected by the flip: a negative height still
/// moves a shadow down.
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

/// Draws a per-pixel layer over the context (source-over), writing straight into its
/// backing store. `shade(x, y)` gets the pixel's top-left corner (top-down coordinates)
/// and returns a premultiplied colour. Must not be called inside a transparency layer.
func composite(_ ctx: CGContext, _ box: (Int, Int, Int, Int), _ shade: (Int, Int) -> Premul) {
    guard let data = ctx.data else { fail("bitmap context has no backing store") }
    let w = ctx.width, h = ctx.height
    let p = data.bindMemory(to: UInt8.self, capacity: w * h * 4)
    for y in max(0, box.1)..<min(h, box.3) {
        for x in max(0, box.0)..<min(w, box.2) {
            let s = shade(x, y)
            if s.a <= 0 { continue }
            let i = (y * w + x) * 4
            let k = 1 - s.a
            let a = min(255, (s.a * 255 + Double(p[i + 3]) * k).rounded())
            p[i] = UInt8(min(a, (s.r * 255 + Double(p[i]) * k).rounded()))
            p[i + 1] = UInt8(min(a, (s.g * 255 + Double(p[i + 1]) * k).rounded()))
            p[i + 2] = UInt8(min(a, (s.b * 255 + Double(p[i + 2]) * k).rounded()))
            p[i + 3] = UInt8(a)
        }
    }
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

// MARK: - The mark

/// Chimera's triangles in mark units (the web UI's viewBox). Each is filled and stroked
/// 133 wide with round joins, so the shape is the polygon grown by 66.5 in every direction.
let markTriangles: [[Pt]] = [
    [Pt(387.5, 212.5), Pt(611.5, 212.5), Pt(499.5, 406.5)],  // top, points down
    [Pt(172.5, 444.5), Pt(172.5, 668.5), Pt(366.5, 556.5)],  // left, points right
    [Pt(826.5, 444.5), Pt(826.5, 668.5), Pt(632.5, 556.5)],  // right, points left
]
/// The way each triangle moves when the mark opens up at small sizes: away from the node.
let markOutward = [Pt(0, -1), Pt(-1, 0), Pt(1, 0)]
let markCorner = 66.5
/// The link node: the point equidistant (31.5) from the three triangles.
let markNode = Pt(499.5, 540.5)
let markNodeRadius = 36.0
/// Distance from the node's centre to the triangles (all three tips).
let markTipDistance = 67.5
/// Centre of the face lighting: the middle of the mark's bounding box.
let markLight = Pt(499.5, 437)

/// A triangle grown by `r` (rounded corners), in pixels.
struct RoundedTriangle {
    let v: [Pt]
    let r: Double
    let normals: [Pt]  // outward unit normal of edge i (v[i] → v[i + 1])
    let minX: Double, minY: Double, maxX: Double, maxY: Double

    init(_ v: [Pt], r: Double) {
        self.v = v
        self.r = r
        let centroid = (v[0] + v[1] + v[2]) * (1.0 / 3)
        normals = (0..<3).map { i in
            let a = v[i], b = v[(i + 1) % 3]
            let e = b - a
            var n = Pt(e.y, -e.x) * (1 / e.length)
            if n.dot(a - centroid) < 0 { n = n * -1 }
            return n
        }
        minX = v.map(\.x).min()! - r
        maxX = v.map(\.x).max()! + r
        minY = v.map(\.y).min()! - r
        maxY = v.map(\.y).max()! + r
    }

    /// Signed distance from `p` to the outline (pixels, negative inside) and the outward
    /// normal of the outline at the nearest point.
    func distance(_ p: Pt) -> (Double, Pt) {
        var best = Double.infinity
        var nearest = p
        var edge = 0
        var inside = true
        for i in 0..<3 {
            let a = v[i]
            let ab = v[(i + 1) % 3] - a
            let ap = p - a
            let t = clamp01(ap.dot(ab) / ab.dot(ab))
            let c = a + ab * t
            let d = (p - c).length
            if d < best {
                best = d
                nearest = c
                edge = i
            }
            if ap.dot(normals[i]) > 0 { inside = false }
        }
        if inside || best < 1e-9 { return (-best - r, normals[edge]) }
        return (best - r, (p - nearest) * (1 / best))
    }

    /// The outline as a path (corner arcs as fine polylines).
    func path(offset: Pt = Pt(0, 0), grow: Double = 0) -> CGPath {
        let path = CGMutablePath()
        let rr = r + grow
        for i in 0..<3 {
            let a = v[i] + offset, b = v[(i + 1) % 3] + offset
            let n = normals[i], n2 = normals[(i + 1) % 3]
            if i == 0 { path.move(to: (a + n * rr).cg) } else { path.addLine(to: (a + n * rr).cg) }
            path.addLine(to: (b + n * rr).cg)
            let a1 = atan2(n.y, n.x)
            var da = atan2(n2.y, n2.x) - a1
            while da > .pi { da -= 2 * .pi }
            while da < -.pi { da += 2 * .pi }
            for s in 1...48 {
                let ang = a1 + da * Double(s) / 48
                path.addLine(to: (b + Pt(cos(ang), sin(ang)) * rr).cg)
            }
        }
        path.closeSubpath()
        return path
    }
}

/// Where and how big the mark is drawn.
struct MarkLayout {
    /// Pixels per mark unit.
    var k: Double
    /// Mark units each triangle moves away from the node (opens the mark up when small).
    var spread: Double
    /// Node radius in mark units.
    var nodeRadius: Double
    /// Pixel position of mark point (0, 0).
    var origin: Pt

    /// Centres the (opened-up) mark's bounding box on `centre`.
    init(k: Double, centre: Pt, spread: Double = 0, nodeRadius: Double = markNodeRadius) {
        self.k = k
        self.spread = spread
        self.nodeRadius = nodeRadius
        let boxCentre = Pt(499.5, (146 - spread + 735) / 2)
        origin = centre - boxCentre * k
    }

    /// The mark opened up so that the node is at least `minNodePx` in radius and at least
    /// `minGapPx` away from the triangles.
    init(k: Double, centre: Pt, minNodePx: Double, minGapPx: Double) {
        let node = max(markNodeRadius, minNodePx / k)
        let gap = max(markTipDistance - markNodeRadius, minGapPx / k)
        let spread = max(0, (node + gap - markTipDistance) / 0.993)  // side tips move 0.993 of it
        self.init(k: k, centre: centre, spread: spread, nodeRadius: node)
    }

    func px(_ p: Pt) -> Pt { Pt(origin.x + p.x * k, origin.y + p.y * k) }
    func mark(_ p: Pt) -> Pt { Pt((p.x - origin.x) / k, (p.y - origin.y) / k) }

    var triangles: [RoundedTriangle] {
        (0..<3).map { i in RoundedTriangle(markTriangles[i].map { px($0 + markOutward[i] * spread) }, r: markCorner * k) }
    }
    var nodeCentre: Pt { px(markNode) }
    var nodeRadiusPx: Double { nodeRadius * k }
    /// Pixel bounds of the mark (with `margin` pixels around it).
    func bounds(margin: Double) -> (Int, Int, Int, Int) {
        let a = px(Pt(106 - spread, 146 - spread)), b = px(Pt(893 + spread, 735))
        return (Int((a.x - margin).rounded(.down)), Int((a.y - margin).rounded(.down)),
                Int((b.x + margin).rounded(.up)), Int((b.y + margin).rounded(.up)))
    }
}

// MARK: - Materials

/// How the mark is finished.
enum Finish {
    /// On the graphite body: brushed metal with a bevelled rim (Chimera's icon).
    case icon
    /// On its own, on any panel: the same metal, outlined in graphite so it reads on light
    /// panels too; `outline` is the outline width in pixels.
    case tray(outline: Double)
}

/// Brightness of the metal at depth `t` (mark units in from the edge) where the edge faces
/// `ny` (vertical component of its outward normal) and the face there is `face`: an outer
/// lip lit from above, a bright line where the rim meets the face, then the face.
func metalLum(face: Double, depth t: Double, ny: Double) -> Double {
    let down = clamp01(ny)
    let width = 7.5 - 3.0 * down
    let lineAt = width - 1.4
    if t < lineAt {
        let lip = lookup(lipTable, ny) - 4.5 * t * clamp01(-ny)  // upper lips fade inwards
        return mix(lip, 204, smoothstep(lineAt - 1.8, lineAt, t))
    }
    return mix(204, face, smoothstep(lineAt, width + 0.8, t))
}

/// The ice gradient at `t` (0 … 1 along the node's diagonal).
func ice(_ t: Double) -> RGB {
    var colour = iceStops[0].1
    for i in 1..<iceStops.count where t >= iceStops[i - 1].0 {
        let (t0, c0) = iceStops[i - 1], (t1, c1) = iceStops[i]
        colour = c0.mixed(c1, clamp01((t - t0) / (t1 - t0)))
    }
    return colour
}

/// Colour of the ice node at pixel `p`.
func iceColour(_ p: Pt, _ L: MarkLayout) -> RGB {
    let c = L.nodeCentre, r = L.nodeRadiusPx
    // DESIGN gradient: along the diagonal from (cx − r, cy − r) to (cx + r, cy + r).
    var colour = ice(clamp01(((p.x - c.x + r) + (p.y - c.y + r)) / (4 * r)))
    // A machined edge like the triangles': lit from above, a little darker below.
    let d = (p - c).length
    let depth = (r - d) / L.k
    let ny = d > 1e-9 ? (p.y - c.y) / d : 0
    let rim = 1 - smoothstep(4, 6.5, depth)
    if ny < 0 {
        colour = colour.mixed(RGB(hex: 0xF2FBFF), rim * 0.55 * (-ny))
    } else {
        colour = colour.mixed(RGB(hex: 0x2E6A86), rim * 0.40 * ny)
    }
    return colour
}

/// The per-pixel shader for the mark: metal triangles and the ice node, supersampled
/// `ss` × `ss` times per pixel.
struct MarkShader {
    let L: MarkLayout
    let tris: [RoundedTriangle]
    let finish: Finish
    let ss: Int

    init(_ L: MarkLayout, finish: Finish, ss: Int) {
        self.L = L
        tris = L.triangles
        self.finish = finish
        self.ss = ss
    }

    func shade(_ x: Int, _ y: Int) -> Premul {
        var acc = Premul()
        let n = Double(ss)
        for sy in 0..<ss {
            for sx in 0..<ss {
                let s = sample(Pt(Double(x) + (Double(sx) + 0.5) / n, Double(y) + (Double(sy) + 0.5) / n), aa: 1 / n)
                acc.r += s.r
                acc.g += s.g
                acc.b += s.b
                acc.a += s.a
            }
        }
        let k = 1 / (n * n)
        acc.r *= k
        acc.g *= k
        acc.b *= k
        acc.a *= k
        return acc
    }

    /// Colour at the point `p`; `aa` is the size of the sample's footprint in pixels.
    func sample(_ p: Pt, aa: Double) -> Premul {
        var out = Premul()
        var outline = 0.0
        if case .tray(let width) = finish { outline = width }
        for (i, tri) in tris.enumerated() {
            if p.x < tri.minX - outline - 1 || p.x > tri.maxX + outline + 1 || p.y < tri.minY - outline - 1 || p.y > tri.maxY + outline + 1 { continue }
            let (sd, normal) = tri.distance(p)
            if outline > 0 {
                let cover = clamp01(0.5 - (sd - outline) / aa)
                if cover > 0 { out = Premul(trayOutline, cover * 0.92).over(out) }
            }
            let cover = clamp01(0.5 - sd / aa)
            if cover <= 0 { continue }
            let q = L.mark(p) - markOutward[i] * L.spread  // lighting stays with the triangle
            let lq = q - markLight
            var face = lookup(faceTable, (lq.x * lq.x + 0.81 * lq.y * lq.y).squareRoot())
            face += i == 0 ? lookup(topBand, abs(q.x - 499.5)) : lookup(sideBand, abs(q.y - 556.5))
            face += brushing(q)
            let lum = metalLum(face: face, depth: max(0, -sd / L.k), ny: normal.y)
            out = Premul(RGB.grey(lum), cover).over(out)
        }
        let c = L.nodeCentre, r = L.nodeRadiusPx
        let dn = (p - c).length - r
        if dn < outline + aa {
            if outline > 0 {
                let cover = clamp01(0.5 - (dn - outline) / aa)
                if cover > 0 { out = Premul(trayOutline, cover * 0.92).over(out) }
            }
            let cover = clamp01(0.5 - dn / aa)
            if cover > 0 { out = Premul(iceColour(p, L), cover).over(out) }
        }
        return out
    }
}

/// Paths of the three triangles and the node, optionally moved by `offset` pixels.
func markPath(_ L: MarkLayout, offset: Pt = Pt(0, 0), grow: Double = 0) -> CGPath {
    let path = CGMutablePath()
    for tri in L.triangles { path.addPath(tri.path(offset: offset, grow: grow)) }
    let c = L.nodeCentre + offset, r = L.nodeRadiusPx + grow
    path.addEllipse(in: CGRect(x: c.x - r, y: c.y - r, width: 2 * r, height: 2 * r))
    return path
}

/// Draws the mark on the graphite body: shadows, side walls and contact line with
/// CoreGraphics, then the metal and the node with the shader. Sizes are in mark units
/// (× k pixels), measured from Chimera's app icon.
func drawMark(_ ctx: CGContext, _ L: MarkLayout) {
    let k = L.k
    let wall = Pt(0, max(0.35, 4 * k))
    // The mark floats above the body: a long, soft lift shadow and a short ambient one.
    // (Shadow offsets ignore the flipped coordinates: a negative height moves it down.)
    for (drop, blur, opacity) in [(54.0, 24.0, 0.40), (6.0, 18.0, 0.30)] {
        ctx.saveGState()
        ctx.setShadow(offset: CGSize(width: 0, height: -drop * k), blur: blur * k, color: srgb(0x000000, opacity))
        ctx.beginTransparencyLayer(auxiliaryInfo: nil)
        ctx.addPath(markPath(L))
        ctx.addPath(markPath(L, offset: wall))
        ctx.setFillColor(srgb(0x1D2024))
        ctx.fillPath()
        ctx.endTransparencyLayer()
        ctx.restoreGState()
    }
    // A dark contact line along the sides and the side walls below the lower edges (the
    // triangles are thick plates seen from a little above).
    ctx.addPath(markPath(L, offset: Pt(0, 1.4 * k), grow: 1.1 * k))
    ctx.setFillColor(srgb(0x0B0D10))
    ctx.fillPath()
    ctx.addPath(markPath(L, offset: wall))
    ctx.setFillColor(srgb(0x303236))
    ctx.fillPath()
    let shader = MarkShader(L, finish: .icon, ss: supersampling(k))
    composite(ctx, L.bounds(margin: 2)) { shader.shade($0, $1) }
}

/// Samples per pixel (per axis): plenty at small sizes, where every pixel matters.
func supersampling(_ k: Double) -> Int { k < 0.1 ? 6 : (k < 0.3 ? 4 : 2) }

// MARK: - Pixel marks

/// The mark drawn pixel by pixel, for the sizes where even an exact rendering of the
/// smooth mark turns to mush (16 and 18 px), in the spirit of Chimera's own 16 px block
/// logo. Each string is the left half of a pixel row (the right half is its mirror
/// image): T is the top triangle, L the left one (mirrored into the right one), o the
/// node; lower case is an edge pixel drawn at half strength and . is empty.
struct PixelMark {
    struct Pixel {
        let x: Int, y: Int
        /// 0, 1, 2: top, left, right triangle; 3: the node.
        let part: Int
        let cover: Double
    }

    let size: Int
    let pixels: [Pixel]

    /// `top` is the pixel row of the first string.
    init(size: Int, top: Int, _ rows: [String]) {
        self.size = size
        var pixels: [Pixel] = []
        for (j, row) in rows.enumerated() {
            for (i, ch) in row.enumerated() where ch != "." {
                let part: Int
                switch ch.uppercased() {
                case "T": part = 0
                case "L": part = 1
                case "O": part = 3
                default: fail("bad pixel mark character \(ch)")
                }
                let cover = ch.isLowercase && ch != "o" ? 0.5 : 1.0
                pixels.append(Pixel(x: i, y: top + j, part: part, cover: cover))
                pixels.append(Pixel(x: size - 1 - i, y: top + j, part: part == 1 ? 2 : part, cover: cover))
            }
        }
        self.pixels = pixels
    }

    func has(_ x: Int, _ y: Int) -> Bool { pixels.contains { $0.x == x && $0.y == y } }

    /// The colour of every pixel: the metal lit like the smooth mark (the pixel grid
    /// stretched over the mark's bounding box), with half the contrast so that the shapes'
    /// outlines stay the strongest thing, and the ice node with its gradient.
    func colours() -> [(Pixel, RGB)] {
        let metal = pixels.filter { $0.part < 3 }, node = pixels.filter { $0.part == 3 }
        let x0 = Double(metal.map(\.x).min()!), x1 = Double(metal.map(\.x).max()! + 1)
        let y0 = Double(metal.map(\.y).min()!), y1 = Double(metal.map(\.y).max()! + 1)
        let nx0 = Double(node.map(\.x).min()!), nx1 = Double(node.map(\.x).max()! + 1)
        let ny0 = Double(node.map(\.y).min()!), ny1 = Double(node.map(\.y).max()! + 1)
        return pixels.map { p in
            let cx = Double(p.x) + 0.5, cy = Double(p.y) + 0.5
            if p.part == 3 {
                let t = ((cx - nx0) + (cy - ny0)) / ((nx1 - nx0) + (ny1 - ny0))
                return (p, ice(t))
            }
            let q = Pt(106 + (cx - x0) / (x1 - x0) * 787, 146 + (cy - y0) / (y1 - y0) * 589)
            let lq = q - markLight
            var lum = lookup(faceTable, (lq.x * lq.x + 0.81 * lq.y * lq.y).squareRoot())
            lum += p.part == 0 ? lookup(topBand, abs(q.x - 499.5)) : lookup(sideBand, abs(q.y - 556.5))
            lum = 170 + (lum - 170) * 0.5
            if !has(p.x, p.y - 1) { lum += 14 }  // edges facing up catch the light
            if !has(p.x, p.y + 1) { lum -= 10 }
            return (p, RGB.grey(lum))
        }
    }
}

/// 16 px macOS app icon (a 12.9 px body).
let pixelMark16Mac = PixelMark(size: 16, top: 4, [
    "......TT",
    "......tT",
    ".......t",
    "...Ll...",
    "...LLl.o",
    "...LLl.o",
    "...Ll...",
])

/// 16 px full-bleed icon and tray icon.
let pixelMark16 = PixelMark(size: 16, top: 3, [
    ".....TTT",
    ".....tTT",
    "......TT",
    "......tT",
    "..l....T",
    "..LLl...",
    "..LLLl.o",
    "..LLLl.o",
    "..LLl...",
    "..l.....",
])

/// 18 px menu bar glyph (1x).
let pixelMark18 = PixelMark(size: 18, top: 3, [
    ".....tTTT",
    ".....TTTT",
    "......TTT",
    "......tTT",
    ".......TT",
    "..Ll....T",
    "..LLLl...",
    "..LLLLl.o",
    "..LLLLl.o",
    "..LLLl...",
    "..Ll.....",
])

/// Draws a pixel mark over the context: with a one-pixel lift shadow on the graphite body
/// (`.icon`) or with a graphite outline for panels of any colour (`.tray`).
func drawPixelMark(_ ctx: CGContext, _ mark: PixelMark, finish: Finish) {
    let colours = mark.colours()
    var layer: [Int: Premul] = [:]  // y * size + x → colour, composited at the end
    let n = mark.size
    func put(_ x: Int, _ y: Int, _ c: Premul) {
        guard x >= 0, y >= 0, x < n, y < n else { return }
        layer[y * n + x] = c.over(layer[y * n + x] ?? Premul())
    }
    switch finish {
    case .icon:
        for (p, _) in colours where !mark.has(p.x, p.y + 1) {
            put(p.x, p.y + 1, Premul(RGB(0, 0, 0), 0.32 * p.cover))
        }
    case .tray:
        for (p, _) in colours {
            for dy in -1...1 {
                for dx in -1...1 where !mark.has(p.x + dx, p.y + dy) {
                    let i = (p.y + dy) * n + p.x + dx
                    let strength = 0.92 * p.cover
                    if strength > (layer[i]?.a ?? 0) { layer[i] = Premul(trayOutline, strength) }
                }
            }
        }
    }
    for (p, c) in colours { put(p.x, p.y, Premul(c, p.cover)) }
    composite(ctx, (0, 0, n, n)) { x, y in layer[y * n + x] ?? Premul() }
}

// MARK: - Icon variants

/// Fills `shape` with the graphite body gradient centred on `rect`.
func drawBody(_ ctx: CGContext, rect: CGRect, shape: CGPath) {
    ctx.saveGState()
    ctx.addPath(shape)
    ctx.clip()
    let centre = CGPoint(x: rect.midX, y: rect.midY)
    ctx.drawRadialGradient(graphiteBody, startCenter: centre, startRadius: 0, endCenter: centre,
                           endRadius: rect.width * 0.643, options: [.drawsAfterEndLocation])
    ctx.restoreGState()
}

/// The mark's layout on the body at `rect`: Chimera's proportions (577 px wide on the
/// 824 px body, centred 9.4 px above the body's middle), opened up when small.
func bodyMarkLayout(_ rect: CGRect) -> MarkLayout {
    let b = Double(rect.width)
    let k = 0.7332 * b / 824
    let centre = Pt(Double(rect.midX), Double(rect.minY) + b * 402.6 / 824)
    // Node at least ~1 px in radius at 16 px, 1.6 px at 32 px, 2 px at 64 px; gaps ≥ ~0.8 px.
    let minNode = lookup([(0.010, 1.05), (0.023, 1.6), (0.046, 2.05), (0.092, 3.6), (0.2, 7.2)], k)
    let minGap = lookup([(0.010, 0.85), (0.023, 1.0), (0.046, 1.5), (0.092, 2.9)], k)
    return MarkLayout(k: k, centre: centre, minNodePx: minNode, minGapPx: minGap)
}

/// macOS app icon: Chimera's rounded square on Apple's grid (824/1024, centred, corner
/// radius 185.4) with its drop shadow, the graphite body and the mark (a pixel mark at 16 px).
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
        ctx.setFillColor(srgb(0x1B1E21))
        ctx.fillPath()
        ctx.restoreGState()
        drawBody(ctx, rect: rect, shape: shape)
        if size == 16 { drawPixelMark(ctx, pixelMark16Mac, finish: .icon) } else { drawMark(ctx, bodyMarkLayout(rect)) }
    }
}

/// Full-bleed rounded square (Chimera's 22.5 % corner radius) for Windows, Linux and the web
/// (a pixel mark at 16 px).
func fullBleedIcon(_ size: Int) -> Bitmap {
    render(size, size) { ctx in
        let s = CGFloat(size)
        let rect = CGRect(x: 0, y: 0, width: s, height: s)
        let radius = s * 185.4 / 824
        drawBody(ctx, rect: rect, shape: CGPath(roundedRect: rect, cornerWidth: radius, cornerHeight: radius, transform: nil))
        if size == 16 { drawPixelMark(ctx, pixelMark16, finish: .icon) } else { drawMark(ctx, bodyMarkLayout(rect)) }
    }
}

/// Tray icon (Windows notification area, Linux StatusNotifierItem): the mark alone in
/// colour, outlined in graphite so it reads on light and on dark panels. `display` is the
/// size in pixels the icon is designed to be seen at (Windows: 16 at 100 %, 32 at 200 %,
/// …; the Linux PNG is scaled down by the panel). 16 px is drawn pixel by pixel.
func trayIcon(_ size: Int, display: Double) -> Bitmap {
    render(size, size) { ctx in
        if size == 16 {
            drawPixelMark(ctx, pixelMark16, finish: .tray(outline: 1))
            return
        }
        let s = Double(size), f = s / display  // pixels per display pixel
        let outline = 1.0 * f
        let margin = 0.5 * f
        // Fit the opened-up mark plus its outline into the square.
        var k = (s - 2 * margin - 2 * outline) / 787
        var L = MarkLayout(k: k, centre: Pt(s / 2, s / 2), minNodePx: 1.25 * f, minGapPx: 0.9 * f)
        for _ in 0..<8 {  // the spread depends on k: settle both
            k = (s - 2 * margin - 2 * outline) / (787 + 2 * L.spread)
            L = MarkLayout(k: k, centre: Pt(s / 2, s / 2), minNodePx: 1.25 * f, minGapPx: 0.9 * f)
        }
        let shader = MarkShader(L, finish: .tray(outline: outline), ss: 6)
        composite(ctx, L.bounds(margin: outline + 2)) { shader.shade($0, $1) }
    }
}

/// Menu bar template glyph (black + alpha; macOS tints it): the three triangles and the
/// node, opened up so the node stands clear; pixel by pixel at 1x. `scale` is 1 or 2.
func menuBarIcon(scale: Int) -> Bitmap {
    let px = 18 * scale
    return render(px, px) { ctx in
        if scale == 1 {
            for p in pixelMark18.pixels {
                ctx.setFillColor(srgb(0x000000, p.cover))
                ctx.fill(CGRect(x: p.x, y: p.y, width: 1, height: 1))
            }
            return
        }
        let s = Double(px), f = Double(scale)
        var k = (s - 1.0 * f) / 787
        var L = MarkLayout(k: k, centre: Pt(s / 2, s / 2), minNodePx: 1.3 * f, minGapPx: 1.1 * f)
        for _ in 0..<8 {
            k = (s - 1.0 * f) / (787 + 2 * L.spread)
            L = MarkLayout(k: k, centre: Pt(s / 2, s / 2), minNodePx: 1.3 * f, minGapPx: 1.1 * f)
        }
        ctx.addPath(markPath(L))
        ctx.setFillColor(srgb(0x000000))
        ctx.fillPath()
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

// 3. Tray icons: every Windows size drawn for itself (16 px at 100 % … 64 px at 400 %);
//    the Linux PNG is drawn for panels that show it at about 20 px.
write(ICO.encode([16, 20, 24, 32, 40, 48, 64].map { trayIcon($0, display: 16) }, bmpUpTo: 48), "internal/tray/icons/tray.ico")
write(PNG.encode(trayIcon(64, display: 20)), "internal/tray/icons/tray.png")

// 4. Menu bar template glyph.
write(PNG.encode(menuBarIcon(scale: 1)), "macos/Resources/MenuBarIcon.png")
write(PNG.encode(menuBarIcon(scale: 2)), "macos/Resources/MenuBarIcon@2x.png")
