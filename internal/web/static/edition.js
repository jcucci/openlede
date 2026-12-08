(function () {
  "use strict";

  var workspace = document.querySelector("[data-edition-workspace]");
  if (!workspace) {
    return;
  }

  var desktopMQ = window.matchMedia ? window.matchMedia("(min-width: 1080px)") : { matches: false };
  var paneCache = Object.create(null);
  var activeController = null;

  function isDesktop() {
    return Boolean(desktopMQ && desktopMQ.matches);
  }

  function isSafeLocalURL(raw) {
    return typeof raw === "string" && raw.length > 0 && raw.charAt(0) === "/" && raw.charAt(1) !== "/" && raw.charAt(1) !== "\\";
  }

  function getCards() {
    return Array.prototype.slice.call(workspace.querySelectorAll("[data-story-card]"));
  }

  function getReadingPane() {
    return workspace.querySelector("[data-reading-pane]");
  }

  function enhanceControls() {
    var editionSelect = workspace.querySelector("[data-edition-select]");
    if (editionSelect) {
      editionSelect.hidden = false;
    }
    var topicSubmit = workspace.querySelector("[data-topic-submit]");
    if (topicSubmit) {
      topicSubmit.hidden = true;
    }
    var shortcutsHint = workspace.querySelector("[data-shortcuts-hint]");
    if (shortcutsHint) {
      shortcutsHint.hidden = false;
    }
  }

  function abortActivePaneFetch(pane) {
    if (activeController && typeof activeController.abort === "function") {
      activeController.abort();
    }
    activeController = null;
    if (pane) {
      pane.removeAttribute("aria-busy");
    }
  }

  function syncThemeReturnTo(localURL) {
    if (!isSafeLocalURL(localURL)) {
      return;
    }
    var input = document.querySelector('.theme-switcher input[name="return_to"]');
    if (input) {
      input.value = localURL;
    }
  }

  function stripStoryParam(pathname, search) {
    if (typeof URLSearchParams === "undefined") {
      return pathname;
    }
    var params = new URLSearchParams(search || "");
    params.delete("story");
    var encoded = params.toString();
    return encoded ? pathname + "?" + encoded : pathname;
  }

  function setActiveCard(targetCard) {
    var cards = getCards();
    cards.forEach(function (card) {
      var isTarget = card === targetCard;
      card.classList.toggle("is-active", isTarget);
      var link = card.querySelector("[data-story-select]");
      if (link) {
        if (isTarget) {
          link.setAttribute("aria-current", "true");
        } else {
          link.removeAttribute("aria-current");
        }
      }
    });
  }

  function parseValidPaneDocument(htmlText) {
    if (typeof DOMParser === "undefined") {
      return null;
    }
    var parsed = new DOMParser().parseFromString(htmlText, "text/html");
    if (parsed.querySelector("header.masthead")) {
      return null;
    }
    if (!parsed.querySelector("[data-reading-pane-story], .empty")) {
      return null;
    }
    return parsed;
  }

  function replacePaneFromDoc(pane, parsed) {
    if (!pane || !parsed) {
      return false;
    }
    var frag = document.createDocumentFragment();
    while (parsed.body.firstChild) {
      frag.appendChild(parsed.body.firstChild);
    }
    pane.replaceChildren(frag);
    pane.scrollTop = 0;
    return true;
  }

  function selectCard(card, opts) {
    if (!card) {
      return;
    }
    opts = opts || {};
    var storyId = card.getAttribute("data-story-id") || "";
    var paneURL = card.getAttribute("data-pane-url") || "";
    var selectURL = card.getAttribute("data-select-url") || "";
    var canonicalURL = card.getAttribute("data-canonical-url") || "";
    var pane = getReadingPane();

    if (!pane || !isSafeLocalURL(paneURL) || typeof window.fetch !== "function" || typeof DOMParser === "undefined") {
      if (isSafeLocalURL(canonicalURL)) {
        window.location.assign(canonicalURL);
      }
      return;
    }

    abortActivePaneFetch(pane);
    setActiveCard(card);

    if (opts.scrollCard && typeof card.scrollIntoView === "function") {
      card.scrollIntoView({ block: "nearest", behavior: "smooth" });
    }

    if (opts.pushHistory && isSafeLocalURL(selectURL) && window.history && typeof window.history.pushState === "function") {
      var currentLoc = window.location.pathname + window.location.search;
      if (currentLoc !== selectURL) {
        window.history.pushState({ storyId: storyId }, "", selectURL);
      }
    }
    syncThemeReturnTo(selectURL);

    if (paneCache[storyId]) {
      var cachedDoc = parseValidPaneDocument(paneCache[storyId]);
      if (cachedDoc) {
        replacePaneFromDoc(pane, cachedDoc);
        return;
      }
      delete paneCache[storyId];
    }

    var controller = typeof AbortController !== "undefined" ? new AbortController() : null;
    activeController = controller;
    pane.setAttribute("aria-busy", "true");

    var fetchOpts = { credentials: "same-origin" };
    if (controller) {
      fetchOpts.signal = controller.signal;
    }

    window.fetch(paneURL, fetchOpts)
      .then(function (res) {
        if (!res.ok) {
          throw new Error("HTTP " + res.status);
        }
        return res.text();
      })
      .then(function (htmlText) {
        if (activeController !== controller) {
          return;
        }
        var parsed = parseValidPaneDocument(htmlText);
        if (!parsed) {
          throw new Error("unexpected pane response");
        }
        paneCache[storyId] = htmlText;
        replacePaneFromDoc(pane, parsed);
        activeController = null;
        pane.removeAttribute("aria-busy");
      })
      .catch(function (err) {
        if (err && err.name === "AbortError") {
          return;
        }
        if (activeController === controller) {
          activeController = null;
          pane.removeAttribute("aria-busy");
        }
        if (isSafeLocalURL(canonicalURL)) {
          window.location.assign(canonicalURL);
        }
      });
  }

  function findCardByStoryID(storyId) {
    if (!storyId) {
      return null;
    }
    var cards = getCards();
    for (var i = 0; i < cards.length; i++) {
      if (cards[i].getAttribute("data-story-id") === String(storyId)) {
        return cards[i];
      }
    }
    return null;
  }

  function getActiveCardIndex(cards) {
    for (var i = 0; i < cards.length; i++) {
      if (cards[i].classList.contains("is-active")) {
        return i;
      }
    }
    return cards.length > 0 ? 0 : -1;
  }

  // Filter dropdowns (edition date & topic).
  workspace.addEventListener("change", function (e) {
    var target = e.target;
    if (!target) {
      return;
    }
    if (target.matches("[data-edition-select]")) {
      if (isSafeLocalURL(target.value)) {
        window.location.assign(target.value);
      }
      return;
    }
    if (target.matches("[data-topic-select]")) {
      var form = target.closest("[data-topic-form]");
      if (form) {
        form.submit();
      }
    }
  });

  // Desktop master-detail story selection.
  workspace.addEventListener("click", function (e) {
    if (!isDesktop()) {
      return;
    }
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) {
      return;
    }
    var target = e.target;
    if (!target || typeof target.closest !== "function") {
      return;
    }
    if (target.closest("button, form, input, select, summary, details, [data-reading-pane], .queue-filter-card")) {
      return;
    }
    var anchor = target.closest("a");
    if (anchor && !anchor.hasAttribute("data-story-select")) {
      return;
    }
    var card = target.closest("[data-story-card]");
    if (!card) {
      return;
    }
    e.preventDefault();
    selectCard(card, { pushHistory: true });
  });

  // Snappy read/save toggle inside the desktop reading pane while keeping counts and queue state in sync.
  workspace.addEventListener("submit", function (e) {
    if (!isDesktop() || typeof window.fetch !== "function" || typeof DOMParser === "undefined") {
      return;
    }
    var form = e.target;
    if (!form || !form.matches("[data-pane-action-form]")) {
      return;
    }
    var actionURL = form.getAttribute("action") || "";
    if (!isSafeLocalURL(actionURL)) {
      return;
    }
    e.preventDefault();
    abortActivePaneFetch(getReadingPane());

    var submitBtn = form.querySelector('button[type="submit"]');
    if (submitBtn) {
      submitBtn.disabled = true;
    }

    var body = new URLSearchParams(new FormData(form));
    window.fetch(actionURL, {
      method: "POST",
      body: body,
      credentials: "same-origin"
    })
      .then(function (res) {
        if (!res.ok) {
          throw new Error("HTTP " + res.status);
        }
        return res.text();
      })
      .then(function (htmlText) {
        var parsed = new DOMParser().parseFromString(htmlText, "text/html");
        var freshWorkspace = parsed.querySelector("[data-edition-workspace]");
        if (!freshWorkspace) {
          throw new Error("missing workspace in response");
        }
        paneCache = Object.create(null);

        var prevScrollY = window.scrollY;
        var prevPane = getReadingPane();
        var prevPaneScroll = prevPane ? prevPane.scrollTop : 0;
        var prevStoryEl = prevPane ? prevPane.querySelector("[data-reading-pane-story]") : null;
        var prevStoryID = prevStoryEl ? prevStoryEl.getAttribute("data-reading-pane-story") : "";

        workspace.className = freshWorkspace.className;
        var frag = document.createDocumentFragment();
        while (freshWorkspace.firstChild) {
          frag.appendChild(freshWorkspace.firstChild);
        }
        workspace.replaceChildren(frag);
        enhanceControls();

        // Keep hidden < 1080px filter bar counts in sync in case the user resizes the viewport.
        var currentFilterBar = document.querySelector(".filter-bar.edition-bar-compact-hide");
        var freshFilterBar = parsed.querySelector(".filter-bar.edition-bar-compact-hide");
        if (currentFilterBar && freshFilterBar) {
          var filterFrag = document.createDocumentFragment();
          while (freshFilterBar.firstChild) {
            filterFrag.appendChild(freshFilterBar.firstChild);
          }
          currentFilterBar.replaceChildren(filterFrag);
        }

        var nextPane = getReadingPane();
        if (nextPane) {
          var nextStoryEl = nextPane.querySelector("[data-reading-pane-story]");
          var nextStoryID = nextStoryEl ? nextStoryEl.getAttribute("data-reading-pane-story") : "";
          nextPane.scrollTop = prevStoryID && nextStoryID === prevStoryID ? prevPaneScroll : 0;
        }
        window.scrollTo(0, prevScrollY);

        // Keep browser URL and theme return_to synced if active story changed or queue became empty.
        var activeCard = workspace.querySelector("[data-story-card].is-active");
        if (window.history && typeof window.history.replaceState === "function") {
          if (activeCard) {
            var nextURL = activeCard.getAttribute("data-select-url") || "";
            if (isSafeLocalURL(nextURL)) {
              window.history.replaceState({ storyId: activeCard.getAttribute("data-story-id") || "" }, "", nextURL);
              syncThemeReturnTo(nextURL);
            }
          } else {
            var cleanedURL = stripStoryParam(window.location.pathname, window.location.search);
            if (isSafeLocalURL(cleanedURL)) {
              window.history.replaceState({}, "", cleanedURL);
              syncThemeReturnTo(cleanedURL);
            }
          }
        }
      })
      .catch(function () {
        if (submitBtn) {
          submitBtn.disabled = false;
        }
        form.submit();
      });
  });

  // Browser back/forward navigation across selected stories.
  window.addEventListener("popstate", function (e) {
    if (!isDesktop()) {
      return;
    }
    var storyId = e.state && e.state.storyId ? String(e.state.storyId) : "";
    if (!storyId && typeof URLSearchParams !== "undefined") {
      storyId = new URLSearchParams(window.location.search).get("story") || "";
    }
    var card = findCardByStoryID(storyId) || getCards()[0];
    if (card) {
      selectCard(card, { pushHistory: false, scrollCard: true });
    }
  });

  // Keyboard shortcuts on desktop split workspace: j/k next/prev, m mark read, s save, r reader.
  document.addEventListener("keydown", function (e) {
    if (!isDesktop() || e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey) {
      return;
    }
    var activeEl = document.activeElement;
    if (activeEl) {
      var tag = activeEl.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || activeEl.isContentEditable) {
        return;
      }
    }

    var key = e.key;
    if (key === "j" || key === "k") {
      var cards = getCards();
      if (cards.length === 0) {
        return;
      }
      var idx = getActiveCardIndex(cards);
      var nextIdx = key === "j" ? Math.min(cards.length - 1, idx + 1) : Math.max(0, idx - 1);
      if (nextIdx !== idx) {
        e.preventDefault();
        selectCard(cards[nextIdx], { pushHistory: true, scrollCard: true });
      }
      return;
    }

    var pane = getReadingPane();
    if (!pane) {
      return;
    }

    if (key === "m" || key === "s") {
      var action = key === "m" ? "read" : "save";
      var actionForm = pane.querySelector('[data-pane-action="' + action + '"]');
      if (actionForm) {
        e.preventDefault();
        if (typeof actionForm.requestSubmit === "function") {
          actionForm.requestSubmit();
        } else {
          actionForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
        }
      }
      return;
    }

    if (key === "r") {
      var readerLink = pane.querySelector("[data-pane-reader-link]");
      if (readerLink) {
        var href = readerLink.getAttribute("href") || "";
        if (isSafeLocalURL(href)) {
          e.preventDefault();
          window.location.assign(href);
        }
      }
    }
  });

  enhanceControls();
})();
