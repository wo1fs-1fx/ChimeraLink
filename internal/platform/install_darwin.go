//go:build darwin

package platform

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"chimeralink/internal/version"
)

// ---------------------------------------------------------------------------------
// Login item (LaunchAgent) — used only when the core runs without the Swift shell.

// launchAgentPath returns ~/Library/LaunchAgents/engineering.chimera.link.plist.
func launchAgentPath() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", version.BundleID+".plist"), nil
}

// launchAgentPlist returns a LaunchAgent property list that starts exe --background at
// login in the user's GUI session.
func launchAgentPlist(exe string) []byte {
	var b strings.Builder
	b.WriteString(plistHeader)
	b.WriteString("<dict>\n")
	b.WriteString("\t<key>Label</key>\n\t<string>" + xmlText(version.BundleID) + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	b.WriteString("\t\t<string>" + xmlText(exe) + "</string>\n")
	b.WriteString("\t\t<string>--background</string>\n")
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>ProcessType</key>\n\t<string>Interactive</string>\n")
	b.WriteString("\t<key>LimitLoadToSessionType</key>\n\t<string>Aqua</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

// setLaunchAtLogin writes or removes the LaunchAgent. It deliberately does not call
// launchctl: the agent takes effect at the next login, and booting it out could kill
// the running instance that launchd started.
func setLaunchAtLogin(enabled bool) error {
	path, err := launchAgentPath()
	if err != nil {
		return err
	}
	if !enabled {
		return removeIfExists(path)
	}
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	return writeFileIn(path, launchAgentPlist(exe), 0o644)
}

func launchAtLogin() bool {
	path, err := launchAgentPath()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	exe, err := ExecutablePath()
	if err != nil {
		return false
	}
	prog := plistProgram(data)
	return prog != "" && samePath(prog, exe)
}

// plistProgram returns ProgramArguments[0] (or Program) of an XML launchd plist.
func plistProgram(data []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	var key, program string
	inArgs := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return program
			}
			return ""
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "key":
			var k string
			if dec.DecodeElement(&k, &se) != nil {
				return ""
			}
			key, inArgs = strings.TrimSpace(k), false
		case "array":
			inArgs = key == "ProgramArguments"
		case "string":
			var s string
			if dec.DecodeElement(&s, &se) != nil {
				return ""
			}
			switch {
			case inArgs:
				return s
			case key == "Program":
				program = s
			}
			key = ""
		}
	}
}

// ---------------------------------------------------------------------------------
// Finder Quick Action ("Send with ChimeraLink").

// quickActionName is the menu title and the workflow bundle name.
const quickActionName = "Send with ChimeraLink"

// quickActionCommand is run by the workflow with the selected files as arguments: it
// hands them to the ChimeraLink app (the Swift shell stages them).
const quickActionCommand = `open -b ` + version.BundleID + ` "$@"`

// quickActionDir returns ~/Library/Services/Send with ChimeraLink.workflow for home.
func quickActionDir(home string) string {
	return filepath.Join(home, "Library", "Services", quickActionName+".workflow")
}

// writeQuickAction creates the workflow bundle (Contents/Info.plist and
// Contents/document.wflow) under home and returns its path.
func writeQuickAction(home string) (string, error) {
	dir := quickActionDir(home)
	contents := filepath.Join(dir, "Contents")
	if err := os.MkdirAll(contents, 0o755); err != nil {
		return "", err
	}
	if err := writeFileAtomic(filepath.Join(contents, "Info.plist"), quickActionInfoPlist(), 0o644); err != nil {
		return "", err
	}
	if err := writeFileAtomic(filepath.Join(contents, "document.wflow"), quickActionDocument(quickActionCommand), 0o644); err != nil {
		return "", err
	}
	return dir, nil
}

// refreshServices asks the pasteboard server to rescan ~/Library/Services.
func refreshServices() error {
	_, err := run(toolPbs, []string{"-update"}, runOpts{timeout: installTimeout})
	return err
}

func installIntegrations() (InstallResult, error) {
	home, err := homeDir()
	if err != nil {
		return InstallResult{}, err
	}
	if _, err := writeQuickAction(home); err != nil {
		return InstallResult{}, err
	}
	res := InstallResult{
		Installed: []string{"Finder Quick Action “" + quickActionName + "”"},
		Notes:     []string{"Right-click files or folders in Finder and choose Quick Actions → " + quickActionName + "."},
	}
	if err := refreshServices(); err != nil {
		res.Notes = append(res.Notes, "If the Quick Action does not show up yet, log out and back in.")
	}
	return res, nil
}

func removeIntegrations() error {
	home, err := homeDir()
	if err != nil {
		return err
	}
	if err := os.RemoveAll(quickActionDir(home)); err != nil {
		return err
	}
	_ = refreshServices()
	return nil
}

// plistHeader starts every generated property list.
const plistHeader = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
`

// xmlText escapes s for XML character data.
func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// quickActionInfoPlist returns Contents/Info.plist of the workflow: an NSServices entry
// for Finder that accepts any file or folder.
func quickActionInfoPlist() []byte {
	return []byte(plistHeader + `<dict>
	<key>NSServices</key>
	<array>
		<dict>
			<key>NSBackgroundColorName</key>
			<string>background</string>
			<key>NSIconName</key>
			<string>NSActionTemplate</string>
			<key>NSMenuItem</key>
			<dict>
				<key>default</key>
				<string>` + xmlText(quickActionName) + `</string>
			</dict>
			<key>NSMessage</key>
			<string>runWorkflowAsService</string>
			<key>NSRequiredContext</key>
			<dict>
				<key>NSApplicationIdentifier</key>
				<string>com.apple.finder</string>
			</dict>
			<key>NSSendFileTypes</key>
			<array>
				<string>public.item</string>
			</array>
		</dict>
	</array>
</dict>
</plist>
`)
}

// quickActionDocument returns Contents/document.wflow: a single Automator "Run Shell
// Script" action (zsh, input passed as arguments) running command, in a Quick Action
// that receives files or folders in Finder and produces no output.
func quickActionDocument(command string) []byte {
	return []byte(strings.Replace(wflowTemplate, "{{COMMAND}}", xmlText(command), 1))
}

// wflowTemplate mirrors what Automator writes for such a Quick Action.
const wflowTemplate = plistHeader + `<dict>
	<key>AMApplicationBuild</key>
	<string>534</string>
	<key>AMApplicationVersion</key>
	<string>2.10</string>
	<key>AMDocumentVersion</key>
	<string>2</string>
	<key>actions</key>
	<array>
		<dict>
			<key>action</key>
			<dict>
				<key>AMAccepts</key>
				<dict>
					<key>Container</key>
					<string>List</string>
					<key>Optional</key>
					<true/>
					<key>Types</key>
					<array>
						<string>com.apple.cocoa.string</string>
					</array>
				</dict>
				<key>AMActionVersion</key>
				<string>2.0.3</string>
				<key>AMApplication</key>
				<array>
					<string>Automator</string>
				</array>
				<key>AMParameterProperties</key>
				<dict>
					<key>COMMAND_STRING</key>
					<dict/>
					<key>CheckedForUserDefaultShell</key>
					<dict/>
					<key>inputMethod</key>
					<dict/>
					<key>shell</key>
					<dict/>
					<key>source</key>
					<dict/>
				</dict>
				<key>AMProvides</key>
				<dict>
					<key>Container</key>
					<string>List</string>
					<key>Types</key>
					<array>
						<string>com.apple.cocoa.string</string>
					</array>
				</dict>
				<key>ActionBundlePath</key>
				<string>/System/Library/Automator/Run Shell Script.action</string>
				<key>ActionName</key>
				<string>Run Shell Script</string>
				<key>ActionParameters</key>
				<dict>
					<key>COMMAND_STRING</key>
					<string>{{COMMAND}}</string>
					<key>CheckedForUserDefaultShell</key>
					<true/>
					<key>inputMethod</key>
					<integer>1</integer>
					<key>shell</key>
					<string>/bin/zsh</string>
					<key>source</key>
					<string></string>
				</dict>
				<key>BundleIdentifier</key>
				<string>com.apple.RunShellScript</string>
				<key>CFBundleVersion</key>
				<string>2.0.3</string>
				<key>CanShowSelectedItemsWhenRun</key>
				<false/>
				<key>CanShowWhenRun</key>
				<true/>
				<key>Category</key>
				<array>
					<string>AMCategoryUtilities</string>
				</array>
				<key>Class Name</key>
				<string>RunShellScriptAction</string>
				<key>InputUUID</key>
				<string>5F7D6C40-1E3B-4C8A-9E52-6B1C0A9D2E01</string>
				<key>Keywords</key>
				<array>
					<string>Shell</string>
					<string>Script</string>
					<string>Command</string>
					<string>Run</string>
					<string>Unix</string>
				</array>
				<key>OutputUUID</key>
				<string>A3B2C1D0-7E6F-4A5B-8C9D-0E1F2A3B4C02</string>
				<key>UUID</key>
				<string>C0FFEE00-4B1D-4E7A-9D3C-2A1B0C9D8E03</string>
				<key>UnlocalizedApplications</key>
				<array>
					<string>Automator</string>
				</array>
				<key>arguments</key>
				<dict>
					<key>0</key>
					<dict>
						<key>default value</key>
						<integer>0</integer>
						<key>name</key>
						<string>inputMethod</string>
						<key>required</key>
						<string>0</string>
						<key>type</key>
						<string>0</string>
						<key>uuid</key>
						<string>0</string>
					</dict>
					<key>1</key>
					<dict>
						<key>default value</key>
						<false/>
						<key>name</key>
						<string>CheckedForUserDefaultShell</string>
						<key>required</key>
						<string>0</string>
						<key>type</key>
						<string>0</string>
						<key>uuid</key>
						<string>1</string>
					</dict>
					<key>2</key>
					<dict>
						<key>default value</key>
						<string></string>
						<key>name</key>
						<string>source</string>
						<key>required</key>
						<string>0</string>
						<key>type</key>
						<string>0</string>
						<key>uuid</key>
						<string>2</string>
					</dict>
					<key>3</key>
					<dict>
						<key>default value</key>
						<string></string>
						<key>name</key>
						<string>COMMAND_STRING</string>
						<key>required</key>
						<string>0</string>
						<key>type</key>
						<string>0</string>
						<key>uuid</key>
						<string>3</string>
					</dict>
					<key>4</key>
					<dict>
						<key>default value</key>
						<string>/bin/sh</string>
						<key>name</key>
						<string>shell</string>
						<key>required</key>
						<string>0</string>
						<key>type</key>
						<string>0</string>
						<key>uuid</key>
						<string>4</string>
					</dict>
				</dict>
				<key>conversionLabel</key>
				<integer>0</integer>
				<key>isViewVisible</key>
				<integer>1</integer>
				<key>location</key>
				<string>309.000000:305.000000</string>
				<key>nibPath</key>
				<string>/System/Library/Automator/Run Shell Script.action/Contents/Resources/Base.lproj/main.nib</string>
			</dict>
			<key>isViewVisible</key>
			<integer>1</integer>
		</dict>
	</array>
	<key>connectors</key>
	<dict/>
	<key>workflowMetaData</key>
	<dict>
		<key>applicationBundleIDsByPath</key>
		<dict>
			<key>/System/Library/CoreServices/Finder.app</key>
			<string>com.apple.finder</string>
		</dict>
		<key>applicationPaths</key>
		<array>
			<string>/System/Library/CoreServices/Finder.app</string>
		</array>
		<key>inputTypeIdentifier</key>
		<string>com.apple.Automator.fileSystemObject</string>
		<key>outputTypeIdentifier</key>
		<string>com.apple.Automator.nothing</string>
		<key>presentationMode</key>
		<integer>15</integer>
		<key>processesInput</key>
		<false/>
		<key>serviceApplicationBundleID</key>
		<string>com.apple.finder</string>
		<key>serviceApplicationPath</key>
		<string>/System/Library/CoreServices/Finder.app</string>
		<key>serviceInputTypeIdentifier</key>
		<string>com.apple.Automator.fileSystemObject</string>
		<key>serviceOutputTypeIdentifier</key>
		<string>com.apple.Automator.nothing</string>
		<key>serviceProcessesInput</key>
		<false/>
		<key>systemImageName</key>
		<string>NSActionTemplate</string>
		<key>useAutomaticInputType</key>
		<false/>
		<key>workflowTypeIdentifier</key>
		<string>com.apple.Automator.servicesMenu</string>
	</dict>
</dict>
</plist>
`
