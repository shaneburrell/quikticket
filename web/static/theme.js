// Apply the stored theme before first paint so there is no flash of the
// wrong palette. Stored values: "light", "dark", or "system" (also the
// default when unset/unknown), which follows prefers-color-scheme. The
// attribute is the daisyUI theme name. External file, not inline: the app
// ships a CSP with script-src 'self'.
(function () {
	var root = document.documentElement;
	var mq = null;
	try {
		mq = window.matchMedia('(prefers-color-scheme: dark)');
	} catch (e) {
		/* no matchMedia: fall back to light */
	}
	function stored() {
		try {
			return localStorage.getItem('qt-theme');
		} catch (e) {
			return null; // private mode: system preference is fine
		}
	}
	function apply() {
		var pref = stored();
		var dark = pref === 'dark' || (pref !== 'light' && !!mq && mq.matches);
		root.setAttribute('data-theme', dark ? 'qt-dark' : 'qt-light');
	}
	apply();
	// Follow OS changes live while the user is on "system".
	if (mq && mq.addEventListener) {
		mq.addEventListener('change', function () {
			var pref = stored();
			if (pref !== 'light' && pref !== 'dark') apply();
		});
	}
})();
