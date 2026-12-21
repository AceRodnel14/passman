// Runs before first paint (CSP allows script-src 'self'): sets data-theme from the cached theme
// so 'auto' users on a dark OS do not flash light, and applies any cached custom favicon.
// Same keys/shapes as src/lib/theme.svelte.js and src/lib/appIcon.svelte.js.
try {
  var t = JSON.parse(localStorage.getItem('passman.theme'));
  var m = t && t.mode;
  document.documentElement.setAttribute('data-theme', m === 'auto' || m === 'dark' ? m : 'light');
} catch {
  /* storage unavailable: the bundle applies the theme later */
}
try {
  var icon = JSON.parse(localStorage.getItem('passman.icon'));
  if (typeof icon === 'string' && icon.indexOf('data:image/svg+xml;base64,') === 0 && icon.length <= 65536) {
    var link = document.querySelector('link[rel="icon"]');
    if (link) {
      link.setAttribute('type', 'image/svg+xml');
      link.setAttribute('href', icon);
    }
  }
} catch {
  /* storage unavailable: the bundle applies the icon later */
}
