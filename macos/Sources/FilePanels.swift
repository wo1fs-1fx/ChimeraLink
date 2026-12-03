import AppKit

/// NSOpenPanel presets used by the menus, the status item and the JS bridge.
@MainActor
enum FilePanels {
    struct Options {
        var files: Bool
        var directories: Bool
        var multiple: Bool
        var createDirectories = false
        var prompt = "Choose"
        var message: String?
    }

    /// "Send Files…": files and folders, several at once.
    static let send = Options(files: true, directories: true, multiple: true, prompt: "Send",
                              message: "Choose files or folders to send")
    /// Bridge `pickFiles`.
    static let files = Options(files: true, directories: false, multiple: true)
    /// Bridge `pickFolder`.
    static let folders = Options(files: false, directories: true, multiple: true)
    /// Bridge `pickDirectory` (download folder).
    static let downloadFolder = Options(files: false, directories: true, multiple: false, createDirectories: true,
                                        message: "Choose where received files are saved")

    /// Shows an open panel — as a sheet on `window` when it is visible and free, else as a
    /// standalone panel — and calls `completion` with the chosen URLs (empty if cancelled).
    static func choose(_ options: Options, attachedTo window: NSWindow?, completion: @escaping ([URL]) -> Void) {
        let panel = NSOpenPanel()
        panel.canChooseFiles = options.files
        panel.canChooseDirectories = options.directories
        panel.allowsMultipleSelection = options.multiple
        panel.canCreateDirectories = options.createDirectories
        panel.resolvesAliases = true
        panel.treatsFilePackagesAsDirectories = false
        panel.prompt = options.prompt
        if let message = options.message { panel.message = message }
        let finish: (NSApplication.ModalResponse) -> Void = { response in
            completion(response == .OK ? panel.urls : [])
        }
        if let window, window.isVisible, window.attachedSheet == nil {
            panel.beginSheetModal(for: window, completionHandler: finish)
        } else {
            AppActivation.activate()
            panel.begin(completionHandler: finish)
        }
    }
}
