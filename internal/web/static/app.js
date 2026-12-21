// The words this script draws come from the server on <body>, in the reader's language; none lives here.
function word(key) { return document.body.getAttribute('data-t-' + key) || ''; }

(function () {
  // Single-key shortcuts can be switched off (WCAG 2.1.4): a speech-input
  // user saying a word with a j in it would otherwise be walking the page.
  // Kept on <html>, which no swap touches, and remembered per browser.
  try { if (window.localStorage.getItem('steps.keys') === 'off') document.documentElement.dataset.keys = 'off'; } catch (err) {}

  function keysOn() { return document.documentElement.dataset.keys !== 'off'; }

  document.addEventListener('click', function (e) {
    if (!e.target.closest('.keystoggle')) return;
    var off = keysOn();
    if (off) document.documentElement.dataset.keys = 'off';
    else delete document.documentElement.dataset.keys;
    try { window.localStorage.setItem('steps.keys', off ? 'off' : 'on'); } catch (err) {}
  });

  // The switcher is inside #statusline, which every polling page now morphs
  // out of band so the attention marks on the OTHER pipelines stay live. That
  // makes an open menu reader state the server does not know about — like a
  // fold on the run page — so it is recorded here and re-applied after a
  // swap, or a reader who opened it watches it shut itself 2.5s later.
  //
  // Delegated rather than bound, for the same reason the step toggles are:
  // the morph replaces these elements, and a listener bound to the copy that
  // was on the page at load is a listener on a node nothing can click.
  //
  // The user menu is the same control at the other end of the line, so the
  // two share one record: at most one is open, and Escape closes it and
  // hands focus back to its button.
  var menus = { pipebtn: 'pipemenu', userbtn: 'usermenu', navbtn: 'sections' };
  var openMenu = '';

  function paintSwitcher() {
    Object.keys(menus).forEach(function (btnId) {
      var btn = document.getElementById(btnId);
      var menu = document.getElementById(menus[btnId]);
      if (!btn || !menu) return;
      menu.classList.toggle('open', openMenu === btnId);
      btn.setAttribute('aria-expanded', String(openMenu === btnId));
    });
  }

  document.addEventListener('click', function (e) {
    var btn = e.target.closest('#pipebtn, #userbtn, #navbtn');
    openMenu = btn && openMenu !== btn.id ? btn.id : '';
    paintSwitcher();
  });

  // auto → light → dark → auto. The head script owns storage; this only asks it for the next state.
  document.addEventListener('click', function (e) {
    if (!e.target.closest('#themebtn')) return;
    window.stepsTheme({ '': 'light', light: 'dark', dark: '' }[document.documentElement.dataset.theme || '']);
  });

  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape' || !openMenu) return;
    var btn = document.getElementById(openMenu);
    openMenu = '';
    paintSwitcher();
    if (btn) btn.focus();
  });

  // A copy button says so where it stands and, for a screen reader, in the
  // polite region beside it; delegated, since the page it lives on polls.
  document.addEventListener('click', function (e) {
    var button = e.target.closest('[data-copy]');
    if (!button || !navigator.clipboard) return;
    navigator.clipboard.writeText(button.getAttribute('data-copy')).then(function () {
      var said = button.parentElement.querySelector('[data-copied]');
      var was = button.textContent;
      button.textContent = word('copied');
      if (said) said.textContent = button.getAttribute('data-copy-said') || word('addresscopied');
      setTimeout(function () { button.textContent = was; if (said) said.textContent = ''; }, 2000);
    });
  });

  // A refresh answered 401 is a session that ended while the page sat open:
  // nothing of the answer is swapped in, the page stops pretending to be
  // live, and the attention line — read by a screen reader as it changes —
  // says what to do, linking back to this page after signing in.
  var signedOut = false;

  document.addEventListener('htmx:before:response', function (e) {
    var ctx = e.detail && e.detail.ctx;
    if (!ctx || !ctx.response || ctx.response.status !== 401) return;
    e.preventDefault();
    if (signedOut) return;
    signedOut = true;
    var holder = document.getElementById('attention');
    if (!holder) return;
    var link = document.createElement('a');
    link.href = '/login?next=' + encodeURIComponent(window.location.pathname + window.location.search);
    link.textContent = word('signedout');
    var item = document.createElement('li');
    item.className = 'atitem at-signedout';
    item.appendChild(link);
    var list = document.createElement('ul');
    list.className = 'attention';
    list.appendChild(item);
    holder.replaceChildren(list);
  });

  // What the reader has folded or unfolded, and which row they are on, are
  // the two pieces of state the SERVER cannot know — and a swap reconciles
  // the row to what the server drew, so both are lost the moment a step
  // changes. Recorded as the reader makes them and re-applied after every
  // swap, which is what keeps a live transcript readable while it grows.
  //
  // Kept in sessionStorage per run as well, because the page reloads itself
  // when a run ends — the moment the server folds every row the reader did
  // not touch — and a Map alone forgets exactly the rows they did.
  var folds = new Map();
  var foldsKey = 'steps.folds:' + window.location.pathname;

  try {
    var stored = JSON.parse(window.sessionStorage.getItem(foldsKey) || '[]');
    if (Array.isArray(stored)) {
      stored.forEach(function (pair) {
        if (Array.isArray(pair) && typeof pair[0] === 'string' && typeof pair[1] === 'boolean') folds.set(pair[0], pair[1]);
      });
    }
  } catch (err) {}

  // Storage throws in private mode, when disabled and when full; the Map
  // still carries the folds for this page's life. Full is the one worth a
  // retry: every run this tab visited keeps a key, and those are what gets
  // dropped so the run on screen still survives its closing reload.
  function persist() {
    var value = JSON.stringify(Array.from(folds));
    try { window.sessionStorage.setItem(foldsKey, value); return; } catch (err) {}
    try {
      for (var i = window.sessionStorage.length - 1; i >= 0; i--) {
        var key = window.sessionStorage.key(i);
        if (key && key !== foldsKey && key.indexOf('steps.folds:') === 0) window.sessionStorage.removeItem(key);
      }
      window.sessionStorage.setItem(foldsKey, value);
    } catch (err) {}
  }

  function remember(key, open) {
    folds.set(key, open);
    persist();
  }

  function applyFolds() {
    folds.forEach(function (open, key) {
      var step = document.querySelector('[data-step="' + CSS.escape(key) + '"]');
      if (step) step.classList.toggle('open', open);
    });
    syncExpanded();
  }

  // A row's toggle says whether it is open. The server draws the default;
  // every fold here, and every morph that redraws the server's, can make it
  // a lie, so it is re-read from the class rather than tracked.
  function syncExpanded() {
    document.querySelectorAll('.step[data-toggle]').forEach(function (step) {
      var toggle = step.querySelector(':scope > .stephead > .steptoggle');
      if (toggle) toggle.setAttribute('aria-expanded', String(step.classList.contains('open')));
    });
  }

  // A shared link names a step; open it so the reader lands on the content
  // rather than on a collapsed row they still have to click. Here rather than
  // in the live-run script, which is where it used to live: the link a person
  // actually pastes is read days later, against a run that finished. Adding
  // the class (rather than opening the body from :target in CSS) is what keeps
  // the chevron honest and the row still collapsible.
  function openHashTarget() {
    if (!window.location.hash) return;
    // Guarded because a fragment is not necessarily a selector: '#2' is a
    // SyntaxError, not a miss, and the throw would escape this IIFE and take
    // every listener registered below it — the fold restore, the toggle
    // handlers, j/k navigation, the palette — with it, on every page.
    var target = null;
    try { target = document.querySelector(window.location.hash); } catch (err) { return; }
    if (!target || !target.classList.contains('step')) return;
    // Its containers too: a passed block is drawn closed, and a row inside
    // one is hidden however open it is. Recorded like any other fold, or the
    // next swap of a live run closes it.
    reveal(target);
  }

  // Before the hash, so a shared link wins over a remembered fold.
  applyFolds();
  openHashTarget();
  window.addEventListener('hashchange', openHashTarget);

  // DELEGATED, deliberately. Bound per-element at load, a step the live
  // stream appended later had no listener at all: it rendered with a chevron,
  // looked expandable, and did nothing when clicked — so an agent whose row
  // collapsed as it finished could only be reopened by reloading the page.
  // One listener on the document covers every step, including the ones that
  // do not exist yet.
  function toggleFrom(target) {
    var head = target.closest('.stephead');
    if (!head) return null;
    var step = head.parentElement;
    return step && step.hasAttribute('data-toggle') ? step : null;
  }

  function fold(step) {
    step.classList.toggle('open');
    if (step.dataset.step) remember(step.dataset.step, step.classList.contains('open'));
    syncExpanded();
  }

  // Tabs over a step that ran more than once — a retried step's attempts, a to: loop's passes. The server selects the newest, by CSS, so a morph never has to hide a panel; a reader's pick is theirs, kept like a fold, and re-applied after every swap because a morph draws the server's selection again.
  var picks = new Map();
  var picksKey = 'steps.picks:' + window.location.pathname;

  try {
    var storedPicks = JSON.parse(window.sessionStorage.getItem(picksKey) || '[]');
    if (Array.isArray(storedPicks)) {
      storedPicks.forEach(function (pair) {
        if (Array.isArray(pair) && typeof pair[0] === 'string' && typeof pair[1] === 'string') picks.set(pair[0], pair[1]);
      });
    }
  } catch (err) {}

  function stripRow(strip) { return strip.closest('.step'); }

  function show(strip, panelId) {
    strip.querySelectorAll('[role="tab"]').forEach(function (tab) {
      var on = tab.getAttribute('aria-controls') === panelId;
      tab.setAttribute('aria-selected', String(on));
      tab.tabIndex = on ? 0 : -1;
      var panel = document.getElementById(tab.getAttribute('aria-controls'));
      if (!panel) return;
      panel.classList.toggle('picked', on);
      panel.parentElement.classList.add('picking');
    });
  }

  function applyPicks() {
    picks.forEach(function (panelId, key) {
      var row = document.querySelector('[data-step="' + CSS.escape(key) + '"]');
      var strip = row && row.querySelector(':scope > .stephead [role="tablist"]');
      if (strip && strip.querySelector('[aria-controls="' + CSS.escape(panelId) + '"]')) show(strip, panelId);
    });
  }

  function pick(tab) {
    var strip = tab.closest('[role="tablist"]');
    var row = stripRow(strip);
    show(strip, tab.getAttribute('aria-controls'));
    if (!row || !row.dataset.step) return;
    picks.set(row.dataset.step, tab.getAttribute('aria-controls'));
    try { window.sessionStorage.setItem(picksKey, JSON.stringify(Array.from(picks))); } catch (err) {}
    // A tab names a panel inside the row; a folded row would hide what the reader just asked for.
    if (!row.classList.contains('open')) {
      row.classList.add('open');
      remember(row.dataset.step, true);
      syncExpanded();
    }
  }

  document.addEventListener('click', function (e) {
    var tab = e.target.closest && e.target.closest('[role="tab"]');
    if (tab && tab.closest('[role="tablist"]')) pick(tab);
  });

  // The WAI-ARIA tabs pattern: one Tab stop per strip, arrows and Home/End move and select. Not j/k, which stay the rows'.
  document.addEventListener('keydown', function (e) {
    var tab = e.target.closest && e.target.closest('[role="tab"]');
    if (!tab || e.metaKey || e.ctrlKey || e.altKey) return;
    var tabs = Array.from(tab.closest('[role="tablist"]').querySelectorAll('[role="tab"]'));
    var at = tabs.indexOf(tab);
    var to;
    switch (e.key) {
      case 'ArrowRight': to = (at + 1) % tabs.length; break;
      case 'ArrowLeft': to = (at - 1 + tabs.length) % tabs.length; break;
      case 'Home': to = 0; break;
      case 'End': to = tabs.length - 1; break;
      default: return;
    }
    e.preventDefault();
    pick(tabs[to]);
    tabs[to].focus();
  });

  applyPicks();

  // <head> is never swapped, so the tab's title and icon follow the #mark
  // the server drew into the statusline, copied rather than recomputed.
  function applyMark() {
    var mark = document.getElementById('mark');
    if (!mark) return;
    var icon = document.getElementById('favicon');
    if (icon && mark.dataset.icon && icon.getAttribute('href') !== mark.dataset.icon) icon.setAttribute('href', mark.dataset.icon);
    var base = document.querySelector('meta[name="title-base"]');
    var title = (mark.dataset.prefix || '') + (base ? base.content : '');
    if (base && document.title !== title) document.title = title;
  }

  // Tracing the pipeline graph: hovering or focusing a box lifts it, its
  // edges and the boxes at their other ends, walking through ghost boxes so a
  // long edge traces to the node it really reaches. The poll morphs the
  // graph's classes back to the server's, so the trace is re-applied after
  // every swap.
  var traced = null;

  function trace() {
    var svg = document.querySelector('svg.dag');
    if (!svg) return;
    svg.querySelectorAll('.lit').forEach(function (el) { el.classList.remove('lit'); });
    var start = traced && svg.querySelector('[data-n="' + CSS.escape(traced) + '"]');
    svg.classList.toggle('tracing', !!start);
    if (!start) return;
    start.classList.add('lit');
    var edges = svg.querySelectorAll('.dagedge');

    function walk(near, far) {
      var frontier = [traced];
      while (frontier.length) {
        var id = frontier.pop();
        edges.forEach(function (edge) {
          if (edge.getAttribute(near) !== id) return;
          edge.classList.add('lit');
          var other = edge.getAttribute(far);
          var node = svg.querySelector('[data-n="' + CSS.escape(other) + '"]');
          if (node) node.classList.add('lit');
          if (other.indexOf('gap:') === 0) frontier.push(other);
        });
      }
    }

    walk('data-from', 'data-to');
    walk('data-to', 'data-from');
  }

  function traceFrom(target) {
    var node = target.closest && target.closest('svg.dag a[data-n]');
    var id = node ? node.getAttribute('data-n') : null;
    if (id === traced) return;
    traced = id;
    trace();
  }

  document.addEventListener('mouseover', function (e) { traceFrom(e.target); });
  document.addEventListener('focusin', function (e) { traceFrom(e.target); });

  document.addEventListener('htmx:after:swap', function () {
    trace();
    applyMark();
    paintSwitcher();
    applyFolds();
    applyPicks();

    if (chosen) {
      var step = document.querySelector('[data-step="' + CSS.escape(chosen) + '"]');
      if (step) step.classList.add('sel');
    }
  });

  // A deferred body's retry button is replaced by what it fetched, and focus
  // on a removed element falls to <body>; it moves to the row's toggle first.
  document.addEventListener('htmx:before:swap', function (e) {
    var source = e.detail && e.detail.ctx && e.detail.ctx.sourceElement;
    var stub = source && source.closest && source.closest('.steplazy');
    if (!stub || !stub.contains(document.activeElement)) return;
    var row = stub.closest('.step');
    var toggle = row && row.querySelector(':scope > .stephead > button.steptoggle');
    if (toggle) toggle.focus({preventScroll: true});
  });

  document.addEventListener('click', function (e) {
    if (e.target.closest('a') || e.target.closest('[role="tab"]')) return;
    var step = toggleFrom(e.target);
    if (step) fold(step);
  });

  // The server folds a block shut under the reader once it passes; a row
  // they are on keeps its containers open, or it vanishes and focus falls to
  // the body.
  document.addEventListener('focusin', function (e) {
    var head = e.target.closest && e.target.closest('.stephead');
    if (head && head.parentElement && head.parentElement.parentElement) reveal(head.parentElement.parentElement);
  });

  // Keyboard navigation over the step tree.
  //
  // A run of any size is read by scanning, and on a tree the scan is the
  // expensive part: the interesting row is three containers deep and the page
  // is tall. j/k walk it, e/c change what is open wholesale, and f goes
  // straight to the thing a person opened a failed run to find.
  var transcript = document.querySelector('.transcript');
  var chosen = null;

  // Not #run-empty: the placeholder is a `.step` that is always in the DOM
  // and hidden by CSS once a real row exists, so an unfiltered walk lands the
  // reader on an invisible row — mid-list, because the stream appends after
  // it — and drops the selection there.
  function steps() { return transcript ? Array.from(transcript.querySelectorAll('.step:not(#run-empty)')) : []; }

  function select(step) {
    if (!step) return;
    steps().forEach(function (other) { other.classList.remove('sel'); });
    step.classList.add('sel');
    chosen = step.dataset.step || null;
    // Focused as well as marked, so Enter and Space reach the row's toggle.
    var toggle = step.querySelector(':scope > .stephead > button.steptoggle');
    if (toggle) toggle.focus({preventScroll: true});
    step.scrollIntoView({block: 'center', behavior: 'smooth'});
  }

  function selected() { return transcript ? transcript.querySelector('.step.sel') : null; }

  // Visible rows only: a row inside a closed block is display:none, and
  // selecting it loses the reader. f and e still see every row.
  function step(by) {
    var all = steps().filter(function (node) { return !node.parentElement.closest('.step.container:not(.open)'); });
    if (!all.length) return;
    // A selection folded out of sight moves from the block that hid it,
    // rather than jumping back to the top.
    var from = selected();
    while (from && all.indexOf(from) < 0) from = from.parentElement && from.parentElement.closest('.step');
    var at = all.indexOf(from);
    select(all[Math.min(Math.max(at + by, 0), all.length - 1)]);
  }

  function foldAll(open) {
    steps().forEach(function (node) {
      if (!node.hasAttribute('data-toggle')) return;
      node.classList.toggle('open', open);
      if (node.dataset.step) folds.set(node.dataset.step, open);
    });
    // Once, not per row: each write serializes every fold, so per row was
    // quadratic on a large transcript.
    persist();
    syncExpanded();
  }

  // The INNERMOST failure: a failed step inside a failed container is the one
  // that actually broke, and every ancestor is failed only because of it.
  function firstFailure() {
    return steps().filter(function (node) {
      return node.classList.contains('failed') && !node.querySelector('.step.failed');
    })[0];
  }

  function reveal(node) {
    for (var at = node; at; at = at.parentElement) {
      if (!at.classList || !at.classList.contains('step')) continue;
      at.classList.add('open');
      if (at.dataset.step) folds.set(at.dataset.step, true);
    }
    persist();
    syncExpanded();
  }

  document.addEventListener('keydown', function (e) {
    if (!transcript || !keysOn() || e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.target.tagName === 'INPUT' || e.target.tagName === 'TEXTAREA') return;

    switch (e.key) {
      case 'j': step(1); break;
      case 'k': step(-1); break;
      case 'e': foldAll(true); break;
      case 'c': foldAll(false); break;
      case 'f':
        var failure = firstFailure();
        if (failure) { reveal(failure); select(failure); }
        break;
      default: return;
    }

    e.preventDefault();
  });

  // The wall greys out once its polls stop landing: a frozen screen that still says green is worse than none. Freshness is the server's render stamp on #wall changing, not a swap event.
  (function () {
    if (!document.getElementById('wall')) return;
    // htmx swaps an error answer too, and a proxy's 502 has no #wall: swapped in, it took the signs and the poll with them. Kept out, the stamp stops changing and the wall greys until the daemon answers again. A 401 is a display revoked or a session ended, so the screen reloads into being asked to sign in.
    document.addEventListener('htmx:before:response', function (e) {
      var ctx = e.detail && e.detail.ctx;
      if (!ctx || !ctx.response || ctx.response.status < 400 || !e.target || e.target.id !== 'wall') return;
      e.preventDefault();
      if (ctx.response.status === 401) window.location.reload();
    });
    var seen = null, heard = Date.now();
    setInterval(function () {
      var wall = document.getElementById('wall');
      var at = wall ? wall.dataset.at : seen;
      if (at !== seen) { seen = at; heard = Date.now(); }
      var after = Number(document.documentElement.dataset.staleAfter) || 10000;
      document.documentElement.classList.toggle('stale', Date.now() - heard > after);
    }, 500);
  })();

  // Keyboard navigation over the root's pipeline table.
  //
  // j/k walk pipelines and h/l walk a row's job cells, so the table is one
  // Tab stop per pipeline rather than one per job. Enter needs nothing here:
  // what has focus is a link. Where the reader is, is kept as a slug and a
  // cell index rather than a node, because the 2.5s morph can replace the
  // node under them, and focus that falls to the body would start the walk
  // over from the top.
  var spot = null;

  function pipelineRows() {
    var wrap = document.getElementById('pipelines-table');
    return wrap ? Array.from(wrap.querySelectorAll('tbody tr[data-slug]')) : [];
  }

  // cell -1 is the row's name. A broken row has no link to land on, so its
  // name cell takes focus itself.
  function spotTarget(row, cell) {
    var cells = row.querySelectorAll('.cell, .mapjob');
    if (cell >= 0 && cells.length) return cells[Math.min(cell, cells.length - 1)];
    var name = row.querySelector('.pname > a') || row.querySelector('.pname');
    if (name.tagName !== 'A') name.setAttribute('tabindex', '-1');
    return name;
  }

  function spotOf(node) {
    var wrap = document.getElementById('pipelines-table');
    var row = wrap && node.closest && node.closest('tr[data-slug]');
    if (!row || !wrap.contains(row)) return null;
    return { slug: row.dataset.slug, cell: Array.prototype.indexOf.call(row.querySelectorAll('.cell, .mapjob'), node) };
  }

  document.addEventListener('focusin', function (e) {
    if (pipelineRows().length) spot = spotOf(e.target) || spot;
  });
  // Leaving for somewhere else forgets the spot; a node the morph removed
  // blurs with nowhere to go, and that is the case the spot is kept for.
  document.addEventListener('focusout', function (e) {
    if (e.relatedTarget && !spotOf(e.relatedTarget)) spot = null;
  });

  document.addEventListener('htmx:after:swap', function () {
    if (!spot || (document.activeElement && document.activeElement !== document.body)) return;
    var row = pipelineRows().filter(function (r) { return r.dataset.slug === spot.slug; })[0];
    if (row) spotTarget(row, spot.cell).focus({preventScroll: true});
  });

  document.addEventListener('keydown', function (e) {
    var rows = pipelineRows();
    if (!rows.length || e.metaKey || e.ctrlKey || e.altKey) return;
    if (!e.target.closest || e.target.closest('input, textarea, select, button, .pipemenu')) return;

    // The arrows only once inside the table: elsewhere they scroll the page.
    var inside = spotOf(e.target);
    var by = keysOn() ? { j: [1, 0], k: [-1, 0], h: [0, -1], l: [0, 1] }[e.key] : null;
    if (!by && inside) by = { ArrowDown: [1, 0], ArrowUp: [-1, 0], ArrowLeft: [0, -1], ArrowRight: [0, 1] }[e.key];
    if (!by) return;

    var at = inside || spot;
    var index = at ? rows.findIndex(function (r) { return r.dataset.slug === at.slug; }) : -1;
    var cell = at ? at.cell : -1;

    if (index < 0) {
      index = 0;
    } else {
      index = Math.min(Math.max(index + by[0], 0), rows.length - 1);
      var cells = rows[index].querySelectorAll('.cell, .mapjob').length;
      cell = Math.min(Math.max(cell + by[1], -1), cells - 1);
    }

    e.preventDefault();
    spotTarget(rows[index], cell).focus();
    rows[index].scrollIntoView({block: 'nearest'});
  });

  var backdrop = document.getElementById('palette-backdrop');
  var palette = document.getElementById('palette');
  var input = document.getElementById('palette-input');
  var list = document.getElementById('palette-list');
  var hits = [];
  var sel = 0;

  // Built as nodes, not as markup. Every value here is a job name, a run id
  // or a pipeline slug, and none of them is validated -- a job name may hold
  // any characters at all. Since the palette began answering about OTHER
  // served pipelines, a name written in one pipeline renders on every other
  // pipeline's page, so an innerHTML template would let a repo you merely
  // serve alongside your own run script on a page you never left.
  // A combobox: focus stays in the input, and aria-activedescendant names the
  // result the arrows are on, which is what a screen reader reads out.
  function draw() {
    list.textContent = '';
    hits.forEach(function (h, i) {
      var li = document.createElement('li');
      li.id = 'palette-opt-' + i;
      li.setAttribute('role', 'option');
      li.setAttribute('aria-selected', String(i === sel));
      if (i === sel) { li.className = 'sel'; }
      li.dataset.url = h.url;
      li.appendChild(el('span', 'kind', h.kind));
      li.appendChild(el('span', '', h.name));
      li.appendChild(el('span', 'hint', h.hint || ''));
      li.addEventListener('click', function () { window.location = li.dataset.url; });
      list.appendChild(li);
    });
    input.setAttribute('aria-expanded', String(hits.length > 0));
    if (hits[sel]) input.setAttribute('aria-activedescendant', 'palette-opt-' + sel);
    else input.removeAttribute('aria-activedescendant');
  }

  function el(tag, cls, text) {
    var node = document.createElement(tag);
    if (cls) { node.className = cls; }
    node.textContent = text;
    return node;
  }

  var pending;
  // Debouncing bounds how OFTEN a search is sent; it does not order the
  // answers. One search now fans out over every served pipeline's store, and
  // under a shared --db file those queries serialize on one connection, so
  // an earlier keystroke can genuinely answer after a later one and redraw
  // the palette with results for a query the operator has moved past. The
  // token is compared before anything is assigned.
  var generation = 0;
  function search() {
    clearTimeout(pending);
    pending = setTimeout(function () {
      var mine = ++generation;
      fetch(palette.dataset.search + '?q=' + encodeURIComponent(input.value))
        .then(function (r) { return r.json(); })
        .then(function (data) {
          if (mine !== generation) { return; }
          hits = data || []; sel = 0; draw();
        })
        // Without this a non-JSON body (an error page) throws inside the
        // promise and the palette sits on whatever it drew last, saying
        // nothing.
        .catch(function () {
          if (mine !== generation) { return; }
          hits = []; sel = 0; draw();
        });
    }, 80);
  }

  function open() {
    backdrop.classList.add('open'); palette.classList.add('open');
    input.value = ''; input.focus(); search();
  }
  function close() {
    backdrop.classList.remove('open'); palette.classList.remove('open');
    input.setAttribute('aria-expanded', 'false');
  }

  backdrop.addEventListener('click', close);
  input.addEventListener('input', search);
  input.addEventListener('keydown', function (e) {
    if (e.key === 'ArrowDown') { sel = Math.min(sel + 1, hits.length - 1); draw(); e.preventDefault(); }
    else if (e.key === 'ArrowUp') { sel = Math.max(sel - 1, 0); draw(); e.preventDefault(); }
    else if (e.key === 'Enter' && hits[sel]) { window.location = hits[sel].url; }
    else if (e.key === 'Escape') { close(); }
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === '/' && keysOn() && !palette.classList.contains('open') && !e.target.closest('input, textarea')) {
      e.preventDefault(); open();
    }
  });
  // Delegated, like the switcher: the button lives in #statusline, which
  // every polling page morphs, and a listener bound at load is bound to a
  // node the morph may have replaced.
  document.addEventListener('click', function (e) {
    if (e.target.closest('#jumpbtn')) open();
  });
})();

// The picker is a plain GET form with an Apply button that works without script; with script it applies on change, and the select's lang.note description is what tells a screen-reader user choosing reloads the page (WCAG 3.2.2).
(function () {
  var form = document.querySelector('form.langs');
  if (!form) return;
  var button = form.querySelector('button');
  if (button) button.hidden = true;
  form.querySelector('select').addEventListener('change', function () { form.requestSubmit(); });
})();

// Keep relative times honest. The server renders the text once; a page left
// open — which is the whole point of the live view — would otherwise keep
// claiming a run started "4s ago" an hour later. Thresholds mirror
// formatDuration in render.go so a reload never visibly reformats anything.
(function () {
  function fmt(ms) {
    if (ms <= 0) return '—';
    if (ms < 1000) return Math.round(ms) + 'ms';
    if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
    var m = Math.floor(ms / 60000);
    var s = Math.floor(ms / 1000) % 60;
    if (m < 60) return m + 'm ' + String(s).padStart(2, '0') + 's';
    var h = Math.floor(m / 60);
    if (h < 24) return h + 'h ' + String(m % 60).padStart(2, '0') + 'm';
    return Math.floor(h / 24) + 'd ' + String(h % 24).padStart(2, '0') + 'h';
  }

  function tick() {
    var now = Date.now();
    document.querySelectorAll('time[data-ago]').forEach(function (node) {
      node.textContent = word('ago').replace('%[1]s', fmt(now - Date.parse(node.dataset.ago)));
    });
    document.querySelectorAll('time[data-elapsed-since]').forEach(function (node) {
      node.textContent = fmt(now - Date.parse(node.dataset.elapsedSince));
    });
    // A tool call is still running while its step is and no turn has come after it; the server cannot say so, because the call is appended once and never re-sent.
    document.querySelectorAll('time[data-call-since]').forEach(function (node) {
      var turn = node.closest('.turn');
      var step = node.closest('.step');
      var later = turn && turn.nextElementSibling;
      while (later && !later.classList.contains('turn')) later = later.nextElementSibling;
      var running = step && step.classList.contains('running') && turn && !later;
      node.textContent = running ? word('running').replace('%[1]s', fmt(now - Date.parse(node.dataset.callSince))) : '';
    });
    // The countdown counterpart: how long until a running agent step's
    // resolved timeout: expires, rather than how long it has run. Floored at
    // "expired" instead of ticking on into a negative duration, which fmt
    // does not format.
    document.querySelectorAll('time[data-deadline]').forEach(function (node) {
      var remaining = Date.parse(node.dataset.deadline) - now;
      node.textContent = remaining <= 0 ? word('expired') : fmt(remaining);
    });
  }

  // A wide table or code block scrolls inside itself, and a region that
  // scrolls but cannot take focus is one a keyboard can never scroll (WCAG
  // 2.1.1). Only the ones that overflow get a tab stop: a docs page has dozens
  // of blocks, and a stop on each that fits would be noise. Watched for size
  // rather than checked once, because a box inside a folded row measures zero
  // until the row is opened.
  var scrollers = new ResizeObserver(function (entries) {
    entries.forEach(function (entry) {
      var el = entry.target;
      if (el.scrollWidth > el.clientWidth) el.setAttribute('tabindex', '0');
      else if (el.getAttribute('tabindex') === '0') el.removeAttribute('tabindex');
    });
  });
  function watchScrollers() {
    document.querySelectorAll('main pre, main table').forEach(function (el) { scrollers.observe(el); });
  }
  watchScrollers();
  document.addEventListener('htmx:after:swap', watchScrollers);

  // A second only when something is actively counting; otherwise half a
  // minute is plenty for text measured in minutes and hours. The wall counts
  // too: its "last heard" is the one line read while everything else is grey.
  var live = document.querySelector('time[data-elapsed-since], time[data-deadline], #wall') !== null;
  setInterval(tick, live ? 1000 : 30000);
})();
