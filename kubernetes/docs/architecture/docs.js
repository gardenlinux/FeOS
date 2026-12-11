// The pages' script: the light and dark themes, and the sidebar's mark on
// the section in view. A file of its own, as the admin panel's
// Content-Security-Policy allows scripts from the page's origin only.
(function () {
  var r = document.documentElement, b = document.getElementById('theme');
  function set(t) {
    if (t === 'light') r.setAttribute('data-theme', 'light'); else r.removeAttribute('data-theme');
    if (b) { var l = t === 'light' ? 'Dark theme' : 'Light theme'; b.title = l; b.setAttribute('aria-label', l); }
  }
  var saved = null; try { saved = localStorage.getItem('docs-theme'); } catch (e) {}
  if (saved) set(saved); else set(window.matchMedia && matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
  if (b) b.addEventListener('click', function () {
    var t = r.getAttribute('data-theme') === 'light' ? 'dark' : 'light'; set(t);
    try { localStorage.setItem('docs-theme', t); } catch (e) {}
  });

  var links = document.querySelectorAll('.side-nav ul.toc a'), secs = [], i;
  for (i = 0; i < links.length; i++) {
    var s = document.getElementById(links[i].getAttribute('href').slice(1));
    if (s) secs.push([s, links[i]]);
  }
  if (!secs.length) return;
  var queued = false;
  function mark() {
    queued = false;
    var y = window.scrollY + 140, cur = secs[0];
    for (var j = 0; j < secs.length; j++) if (secs[j][0].offsetTop <= y) cur = secs[j];
    if (window.innerHeight + window.scrollY >= document.body.scrollHeight - 4) cur = secs[secs.length - 1];
    for (var k = 0; k < secs.length; k++) secs[k][1].classList.toggle('active', secs[k] === cur);
  }
  window.addEventListener('scroll', function () { if (!queued) { queued = true; requestAnimationFrame(mark); } }, { passive: true });
  mark();
})();
