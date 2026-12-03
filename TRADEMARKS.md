# Names and branding

ChimeraLink's code and documentation are released under the [MIT License](LICENSE). The
MIT License covers the code and the documentation only. It grants no rights to:

- the names "Chimera" and "ChimeraLink";
- the ChimeraLink mark: the three triangles with the link node;
- the app icon, the menu bar and tray icons, and the other branding of the Chimera family
  of apps (<https://chimera.engineering>).

**Forks use their own name and icon.** If you publish a modified version, give it a name
of your own and replace the icons and the mark. `scripts/make-icons.swift` draws the
icons, and the files it writes are in `assets/icons/`, `internal/tray/icons/`,
`internal/platform/icons/`, `macos/Resources/` and `web/static/favicon.png`. The mark is
also drawn inline in three places: `web/static/index.html` (the ChimeraLink window),
`web/static/lib.js` (its rows of LED dots, which the window's receive switch and welcome
sheet are drawn from, and the notice page a closed window leaves behind, with its tab icon)
and `internal/app/share.go` (the download page that other computers open).

**The font keeps its own license.** The Archivo font that the interface uses is under
the SIL Open Font License 1.1 ([web/static/fonts/OFL.txt](web/static/fonts/OFL.txt)), not
the MIT License. The other third-party components and their licenses are listed in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
