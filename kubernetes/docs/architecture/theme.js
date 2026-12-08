// The page's light and dark themes; a file of its own, as the admin panel's
// Content-Security-Policy allows scripts from the page's origin only.
(function () {
  var b = document.getElementById('theme'), r = document.documentElement;
  function set(t) { if (t === 'light') r.setAttribute('data-theme', 'light'); else r.removeAttribute('data-theme'); b.textContent = t === 'light' ? 'Dark' : 'Light'; }
  var saved = null; try { saved = localStorage.getItem('docs-theme'); } catch (e) {}
  if (saved) set(saved); else if (window.matchMedia && matchMedia('(prefers-color-scheme: light)').matches) set('light');
  b.addEventListener('click', function () { var t = r.getAttribute('data-theme') === 'light' ? 'dark' : 'light'; set(t); try { localStorage.setItem('docs-theme', t); } catch (e) {} });
})();
