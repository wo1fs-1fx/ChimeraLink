// ChimeraLink UI — runs synchronously before the first paint (app.js is a deferred
// module). Inside the macOS shell, mark <html> so the layout reserves room for
// the window's traffic lights from the very first frame (no layout jump).
(function () {
  var w = window.webkit;
  if (w && w.messageHandlers && w.messageHandlers.chimeralink) {
    document.documentElement.classList.add('shell-mac');
  }
})();
