(function () {
  "use strict";

  var workspace = document.querySelector("[data-edition-workspace]");
  if (!workspace) {
    return;
  }

  var desktopMQ = window.matchMedia ? window.matchMedia("(min-width: 1080px)") : { matches: false };
  var reducedMotionMQ = window.matchMedia ? window.matchMedia("(prefers-reduced-motion: reduce)") : { matches: false };
  var activeFilter = workspace.getAttribute("data-edition-filter") || "";
  var activeTopic = workspace.getAttribute("data-edition-topic") || "";
  var editionDate = workspace.getAttribute("data-edition-date") || "";
  var clearFilterURL = workspace.getAttribute("data-clear-filter-url") || "/";
  var hideReadEnabled = workspace.getAttribute("data-hide-read") === "1";
  var hideReadReturnTo = workspace.getAttribute("data-hide-read-return-to") || "/";
  var paneCache = Object.create(null);
  var activeController = null;
  var paneFetchSeq = 0;
  var actionSeq = 0;
  var latestCountsSeq = 0;
  var storyActionSeq = Object.create(null);

  function isDesktop() {
    return Boolean(desktopMQ && desktopMQ.matches);
  }

  function prefersReducedMotion() {
    return Boolean(reducedMotionMQ && reducedMotionMQ.matches);
  }

  function isSafeLocalURL(raw) {
    return typeof raw === "string" && raw.length > 0 && raw.charAt(0) === "/" && raw.charAt(1) !== "/" && raw.charAt(1) !== "\\";
  }

  function getCards() {
    return Array.prototype.slice.call(workspace.querySelectorAll('[data-story-card]:not([data-removing="1"])'));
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
    paneFetchSeq++;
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

  function syncQueueReaderState(readingStoryId) {
    var links = workspace.querySelectorAll("[data-queue-reader]");
    for (var i = 0; i < links.length; i++) {
      var link = links[i];
      var isReading = readingStoryId !== "" && link.getAttribute("data-queue-reader") === String(readingStoryId);
      link.classList.toggle("is-reading", isReading);
      link.textContent = isReading ? "Reading \u25cf" : "Reader \u2192";
    }
  }

  function buildReaderPaneURL(readerURL, returnToURL) {
    if (!isSafeLocalURL(readerURL)) {
      return "";
    }
    var sep = readerURL.indexOf("?") === -1 ? "?" : "&";
    var url = readerURL + sep + "pane=1";
    if (isSafeLocalURL(returnToURL)) {
      url += "&return_to=" + encodeURIComponent(returnToURL);
    }
    return url;
  }

  function pruneAutoReadCards(exceptCard) {
    if (activeFilter !== "unread") {
      return;
    }
    var cards = getCards();
    for (var i = 0; i < cards.length; i++) {
      var c = cards[i];
      if (c === exceptCard) {
        continue;
      }
      if (c.getAttribute("data-auto-read") === "1" && c.getAttribute("data-story-read") === "1") {
        removeCardForFilter(c, c.getAttribute("data-story-id") || "", { keepSelection: true });
      }
    }
  }

  function syncInlineReaderAutoRead(card, pane, countSeq) {
    if (!card || !pane) {
      return;
    }
    var paneInner = pane.querySelector("[data-reading-pane-story]");
    if (!paneInner) {
      return;
    }
    var storyId = card.getAttribute("data-story-id") || "";
    var isRead = paneInner.getAttribute("data-pane-story-read") === "1";
    var isSaved = paneInner.getAttribute("data-pane-story-saved") === "1";
    var wasRead = card.getAttribute("data-story-read") === "1";
    if (isRead && !wasRead) {
      delete paneCache[storyId];
      syncCardState(card, { read: true, saved: isSaved });
      card.setAttribute("data-auto-read", "1");
    }
    if (typeof countSeq === "number" && countSeq < latestCountsSeq) {
      return;
    }
    var allRaw = paneInner.getAttribute("data-counts-all");
    var unreadRaw = paneInner.getAttribute("data-counts-unread");
    var savedRaw = paneInner.getAttribute("data-counts-saved");
    if (allRaw !== null && unreadRaw !== null && savedRaw !== null) {
      var allNum = parseInt(allRaw, 10);
      var unreadNum = parseInt(unreadRaw, 10);
      var savedNum = parseInt(savedRaw, 10);
      if (!isNaN(allNum) && !isNaN(unreadNum) && !isNaN(savedNum)) {
        if (typeof countSeq === "number") {
          latestCountsSeq = countSeq;
        }
        syncFilterCounts({ all: allNum, unread: unreadNum, saved: savedNum });
      }
    }
  }

  function openReaderInPane(card, readerURL, opts) {
    if (!card || !isSafeLocalURL(readerURL)) {
      return;
    }
    opts = opts || {};
    var storyId = card.getAttribute("data-story-id") || "";
    var selectURL = card.getAttribute("data-select-url") || "";
    var pane = getReadingPane();

    if (!pane || typeof window.fetch !== "function" || typeof DOMParser === "undefined") {
      window.location.assign(readerURL);
      return;
    }

    abortActivePaneFetch(pane);
    var reqSeq = paneFetchSeq;
    var countSeq = ++actionSeq;
    setActiveCard(card);
    pruneAutoReadCards(card);
    syncQueueReaderState(storyId);

    if (opts.scrollCard && typeof card.scrollIntoView === "function") {
      card.scrollIntoView({ block: "nearest", behavior: "smooth" });
    }

    if (isSafeLocalURL(selectURL) && window.history) {
      var currentLoc = window.location.pathname + window.location.search;
      if (opts.pushHistory && typeof window.history.pushState === "function" && currentLoc !== selectURL) {
        window.history.pushState({ storyId: storyId }, "", selectURL);
      } else if (opts.replaceHistory && typeof window.history.replaceState === "function" && currentLoc !== selectURL) {
        window.history.replaceState({ storyId: storyId }, "", selectURL);
      }
    }
    syncThemeReturnTo(selectURL);

    var returnTo = isSafeLocalURL(selectURL) ? selectURL : (window.location.pathname + window.location.search);
    var fetchURL = buildReaderPaneURL(readerURL, returnTo);
    if (!fetchURL) {
      window.location.assign(readerURL);
      return;
    }

    var controller = typeof AbortController !== "undefined" ? new AbortController() : null;
    activeController = controller;
    pane.setAttribute("aria-busy", "true");

    var fetchOpts = { credentials: "same-origin" };
    if (controller) {
      fetchOpts.signal = controller.signal;
    }

    // Never cache live-fetched copyrighted article text in paneCache.
    window.fetch(fetchURL, fetchOpts)
      .then(function (res) {
        if (!res.ok && res.status !== 403 && res.status !== 400) {
          throw new Error("HTTP " + res.status);
        }
        return res.text();
      })
      .then(function (htmlText) {
        if (reqSeq !== paneFetchSeq) {
          return;
        }
        var parsed = parseValidPaneDocument(htmlText);
        if (!parsed) {
          throw new Error("unexpected reader pane response");
        }
        replacePaneFromDoc(pane, parsed);
        syncInlineReaderAutoRead(card, pane, countSeq);
        updatePaneCounter();
        activeController = null;
        pane.removeAttribute("aria-busy");
      })
      .catch(function (err) {
        if (reqSeq !== paneFetchSeq) {
          return;
        }
        activeController = null;
        pane.removeAttribute("aria-busy");
        if (err && err.name === "AbortError") {
          return;
        }
        syncQueueReaderState("");
        window.location.assign(readerURL);
      });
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
    var reqSeq = paneFetchSeq;
    setActiveCard(card);
    pruneAutoReadCards(card);
    syncQueueReaderState("");

    if (opts.scrollCard && typeof card.scrollIntoView === "function") {
      card.scrollIntoView({ block: "nearest", behavior: "smooth" });
    }

    if (isSafeLocalURL(selectURL) && window.history) {
      var currentLoc = window.location.pathname + window.location.search;
      if (opts.pushHistory && typeof window.history.pushState === "function" && currentLoc !== selectURL) {
        window.history.pushState({ storyId: storyId }, "", selectURL);
      } else if (opts.replaceHistory && typeof window.history.replaceState === "function" && currentLoc !== selectURL) {
        window.history.replaceState({ storyId: storyId }, "", selectURL);
      }
    }
    syncThemeReturnTo(selectURL);

    if (paneCache[storyId]) {
      var cachedDoc = parseValidPaneDocument(paneCache[storyId]);
      if (cachedDoc) {
        replacePaneFromDoc(pane, cachedDoc);
        updatePaneCounter();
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
        if (reqSeq !== paneFetchSeq) {
          return;
        }
        var parsed = parseValidPaneDocument(htmlText);
        if (!parsed) {
          throw new Error("unexpected pane response");
        }
        paneCache[storyId] = htmlText;
        replacePaneFromDoc(pane, parsed);
        updatePaneCounter();
        activeController = null;
        pane.removeAttribute("aria-busy");
      })
      .catch(function (err) {
        if (reqSeq !== paneFetchSeq) {
          return;
        }
        activeController = null;
        pane.removeAttribute("aria-busy");
        if (err && err.name === "AbortError") {
          return;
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

  function removeBadgeWithSpace(badge) {
    if (!badge) {
      return;
    }
    var next = badge.nextSibling;
    if (next && next.nodeType === 3 && /^\s+$/.test(next.nodeValue || "")) {
      next.parentNode.removeChild(next);
    }
    if (badge.parentNode) {
      badge.parentNode.removeChild(badge);
    }
  }

  function createBadge(className, label) {
    var span = document.createElement("span");
    span.className = "pill " + className;
    span.textContent = label;
    return span;
  }

  function syncTitleBadges(titleEl, isSaved, isRead) {
    if (!titleEl) {
      return;
    }
    var link = titleEl.querySelector("a");
    if (!link) {
      return;
    }

    var savedBadge = titleEl.querySelector(".saved-badge");
    var readBadge = titleEl.querySelector(".read-badge");

    if (isSaved && !savedBadge) {
      savedBadge = createBadge("saved-badge", "Saved");
      var savedAnchor = readBadge || link;
      titleEl.insertBefore(savedBadge, savedAnchor);
      titleEl.insertBefore(document.createTextNode(" "), savedAnchor);
    } else if (!isSaved && savedBadge) {
      removeBadgeWithSpace(savedBadge);
    }

    readBadge = titleEl.querySelector(".read-badge");
    if (isRead && !readBadge) {
      readBadge = createBadge("read-badge", "Read");
      titleEl.insertBefore(readBadge, link);
      titleEl.insertBefore(document.createTextNode(" "), link);
    } else if (!isRead && readBadge) {
      removeBadgeWithSpace(readBadge);
    }
  }

  function syncActionForms(container, isRead, isSaved) {
    if (!container) {
      return;
    }
    var readForms = container.querySelectorAll('[data-story-action="read"], [data-pane-action="read"]');
    for (var i = 0; i < readForms.length; i++) {
      var readInput = readForms[i].querySelector('input[name="read"]');
      if (readInput) {
        readInput.value = isRead ? "0" : "1";
      }
      var readBtn = readForms[i].querySelector('button[type="submit"]');
      if (readBtn) {
        readBtn.textContent = isRead ? "Mark unread" : "Mark read";
      }
    }

    var saveForms = container.querySelectorAll('[data-story-action="save"], [data-pane-action="save"]');
    for (var j = 0; j < saveForms.length; j++) {
      var saveInput = saveForms[j].querySelector('input[name="saved"]');
      if (saveInput) {
        saveInput.value = isSaved ? "0" : "1";
      }
      var saveBtn = saveForms[j].querySelector('button[type="submit"]');
      if (saveBtn) {
        saveBtn.textContent = isSaved ? "Unsave" : "Save";
        saveBtn.classList.toggle("btn-saved", Boolean(isSaved));
      }
    }
  }

  function syncCardState(card, state) {
    if (!card) {
      return;
    }
    var isRead = Boolean(state.read);
    var isSaved = Boolean(state.saved);

    card.classList.toggle("is-read", isRead);
    card.setAttribute("data-story-read", isRead ? "1" : "0");
    card.setAttribute("data-story-saved", isSaved ? "1" : "0");

    syncTitleBadges(card.querySelector(".story-title"), isSaved, isRead);

    var queueMeta = card.querySelector(".story-queue-meta");
    if (queueMeta) {
      var indicatorContainer = queueMeta.querySelector(".story-queue-indicators") || queueMeta;
      var indicator = queueMeta.querySelector(".story-read-indicator");
      if (isRead && !indicator) {
        indicator = document.createElement("span");
        indicator.className = "story-read-indicator";
        indicator.textContent = "\u2713 Read";
        var readerPill = indicatorContainer.querySelector("[data-queue-reader]");
        if (readerPill) {
          indicatorContainer.insertBefore(indicator, readerPill);
        } else {
          indicatorContainer.appendChild(indicator);
        }
      } else if (!isRead && indicator) {
        indicator.parentNode.removeChild(indicator);
      }
    }

    var readerCta = card.querySelector(".story-reader-cta");
    if (readerCta) {
      readerCta.classList.toggle("btn-primary", !isRead);
    }

    syncActionForms(card, isRead, isSaved);
  }

  function syncPaneState(storyId, state) {
    var pane = getReadingPane();
    if (!pane) {
      return;
    }
    var paneInner = pane.querySelector("[data-reading-pane-story]");
    if (!paneInner || paneInner.getAttribute("data-reading-pane-story") !== String(storyId)) {
      return;
    }
    var isRead = Boolean(state.read);
    var isSaved = Boolean(state.saved);

    syncTitleBadges(paneInner.querySelector(".reading-pane-title"), isSaved, isRead);

    var readAtEl = paneInner.querySelector("[data-pane-read-at]");
    if (readAtEl) {
      readAtEl.textContent = isRead && state.read_at ? " \u00b7 Read " + state.read_at : "";
    }

    syncActionForms(paneInner, isRead, isSaved);
  }

  function syncFilterCounts(counts) {
    if (!counts) {
      return;
    }
    var keys = ["all", "unread", "saved"];
    for (var k = 0; k < keys.length; k++) {
      var key = keys[k];
      if (typeof counts[key] !== "number") {
        continue;
      }
      var els = document.querySelectorAll('[data-filter-count="' + key + '"]');
      for (var i = 0; i < els.length; i++) {
        els[i].textContent = String(counts[key]);
      }
    }
  }

  function storyMatchesActiveFilter(state) {
    if (activeFilter === "unread") {
      return !state.read;
    }
    if (activeFilter === "saved") {
      return Boolean(state.saved);
    }
    return true;
  }

  function updatePaneCounter() {
    var pane = getReadingPane();
    if (!pane) {
      return;
    }
    var counterEl = pane.querySelector("[data-pane-counter]");
    if (!counterEl) {
      return;
    }
    var cards = getCards();
    if (cards.length === 0) {
      return;
    }
    var idx = getActiveCardIndex(cards);
    if (idx >= 0) {
      counterEl.textContent = "Story " + (idx + 1) + " of " + cards.length;
    }
  }

  function renderFilteredEmptyState() {
    workspace.classList.add("is-empty");

    var queueList = workspace.querySelector("[data-story-queue]");
    if (queueList && queueList.parentNode) {
      queueList.parentNode.removeChild(queueList);
    }
    var shortcutsHint = workspace.querySelector("[data-shortcuts-hint]");
    if (shortcutsHint && shortcutsHint.parentNode) {
      shortcutsHint.parentNode.removeChild(shortcutsHint);
    }
    var pane = getReadingPane();
    if (pane) {
      abortActivePaneFetch(pane);
      if (pane.parentNode) {
        pane.parentNode.removeChild(pane);
      }
    }

    var queueCol = workspace.querySelector(".edition-queue-col");
    if (queueCol && !queueCol.querySelector(".empty")) {
      var emptyDiv = document.createElement("div");
      emptyDiv.className = "empty";

      var msgP = document.createElement("p");
      var filterWord = activeFilter === "unread" ? " unread" : activeFilter === "saved" ? " saved" : "";
      msgP.appendChild(document.createTextNode("No" + filterWord + " stories "));
      if (activeTopic) {
        msgP.appendChild(document.createTextNode("in "));
        var strong = document.createElement("strong");
        strong.textContent = activeTopic;
        msgP.appendChild(strong);
        msgP.appendChild(document.createTextNode(" "));
      }
      msgP.appendChild(document.createTextNode("for " + editionDate + "."));
      emptyDiv.appendChild(msgP);

      var clearURL = isSafeLocalURL(clearFilterURL) ? clearFilterURL : "/";
      var actionsDiv = document.createElement("div");
      actionsDiv.className = "empty-actions";

      var btnLink = document.createElement("a");
      btnLink.className = "btn";
      btnLink.setAttribute("href", clearURL);
      btnLink.textContent = "Show all stories";
      actionsDiv.appendChild(btnLink);

      if (hideReadEnabled) {
        var prefForm = document.createElement("form");
        prefForm.className = "inline-form";
        prefForm.method = "post";
        prefForm.action = "/preferences/hide-read";

        var hideInput = document.createElement("input");
        hideInput.type = "hidden";
        hideInput.name = "hide_read";
        hideInput.value = "0";
        prefForm.appendChild(hideInput);

        var retInput = document.createElement("input");
        retInput.type = "hidden";
        retInput.name = "return_to";
        retInput.value = isSafeLocalURL(hideReadReturnTo) ? hideReadReturnTo : "/";
        prefForm.appendChild(retInput);

        var offBtn = document.createElement("button");
        offBtn.className = "btn";
        offBtn.type = "submit";
        offBtn.textContent = "Turn off Hide read";
        prefForm.appendChild(offBtn);

        actionsDiv.appendChild(prefForm);
      }

      emptyDiv.appendChild(actionsDiv);

      queueCol.appendChild(emptyDiv);
    }

    if (window.history && typeof window.history.replaceState === "function") {
      var cleanedURL = stripStoryParam(window.location.pathname, window.location.search);
      if (isSafeLocalURL(cleanedURL)) {
        window.history.replaceState({}, "", cleanedURL);
        syncThemeReturnTo(cleanedURL);
      }
    }
  }

  function removeCardForFilter(card, storyId, opts) {
    opts = opts || {};
    var keepSelection = Boolean(opts.keepSelection);
    if (!card) {
      if (!keepSelection && getCards().length === 0) {
        renderFilteredEmptyState();
      }
      return;
    }

    var cards = getCards();
    var idx = cards.indexOf(card);
    var nextCard = idx >= 0 ? (cards[idx + 1] || cards[idx - 1] || null) : null;
    var pane = getReadingPane();
    var paneStoryEl = pane ? pane.querySelector("[data-reading-pane-story]") : null;
    var paneStoryID = paneStoryEl ? paneStoryEl.getAttribute("data-reading-pane-story") : "";
    var wasActive = !keepSelection && (card.classList.contains("is-active") || (paneStoryID !== "" && paneStoryID === String(storyId)));
    var hadFocus = !keepSelection && Boolean(document.activeElement && card.contains(document.activeElement));

    card.setAttribute("data-removing", "1");
    card.classList.add("is-removing");
    if (keepSelection) {
      delete paneCache[String(storyId)];
    } else {
      paneCache = Object.create(null);
    }

    var remaining = getCards();
    if (remaining.length > 0) {
      if (wasActive && nextCard) {
        if (isDesktop()) {
          selectCard(nextCard, { pushHistory: false, replaceHistory: true, scrollCard: false });
        } else {
          setActiveCard(nextCard);
        }
      } else {
        updatePaneCounter();
      }
    } else if (pane && !keepSelection) {
      abortActivePaneFetch(pane);
    }

    function finalizeRemoval() {
      var section = card.closest ? card.closest(".topic-section") : null;
      if (card.parentNode) {
        card.parentNode.removeChild(card);
      }
      if (section && section.parentNode && !section.querySelector("[data-story-card]")) {
        section.parentNode.removeChild(section);
      }
      if (getCards().length === 0 && !workspace.querySelector("[data-story-card]")) {
        renderFilteredEmptyState();
        return;
      }
      if (hadFocus && nextCard && nextCard.isConnected) {
        var nextLink = nextCard.querySelector("[data-story-select]");
        if (nextLink && typeof nextLink.focus === "function") {
          try {
            nextLink.focus({ preventScroll: true });
          } catch (_) {
            // Older browsers without FocusOptions support; skip focus shift to avoid scroll jump.
          }
        }
      }
    }

    if (prefersReducedMotion()) {
      finalizeRemoval();
    } else {
      window.setTimeout(finalizeRemoval, 160);
    }
  }

  function syncPaneOnDesktopSwitch() {
    if (!isDesktop()) {
      return;
    }
    var pane = getReadingPane();
    if (!pane) {
      return;
    }
    var cards = getCards();
    if (cards.length === 0) {
      return;
    }
    var activeCard = workspace.querySelector('[data-story-card].is-active:not([data-removing="1"])') || cards[0];
    var paneStoryEl = pane.querySelector("[data-reading-pane-story]");
    var paneStoryID = paneStoryEl ? paneStoryEl.getAttribute("data-reading-pane-story") : "";
    if (activeCard && activeCard.getAttribute("data-story-id") !== paneStoryID) {
      selectCard(activeCard, { pushHistory: false, replaceHistory: false, scrollCard: false });
    } else {
      updatePaneCounter();
    }
  }

  if (desktopMQ && typeof desktopMQ.addEventListener === "function") {
    desktopMQ.addEventListener("change", syncPaneOnDesktopSwitch);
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

  // Desktop master-detail story selection and inline Summary <-> Reader View switching.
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

    // Inline Reader View controls inside the right reading pane.
    var paneReaderLink = target.closest("[data-pane-reader-link], [data-pane-reader-source]");
    if (paneReaderLink && target.closest("[data-reading-pane]")) {
      var paneReaderURL = paneReaderLink.getAttribute("data-reader-url") || paneReaderLink.getAttribute("href") || "";
      var activeCards = getCards();
      var activeIdx = getActiveCardIndex(activeCards);
      var currentCard = activeIdx >= 0 ? activeCards[activeIdx] : null;
      if (currentCard && isSafeLocalURL(paneReaderURL)) {
        e.preventDefault();
        openReaderInPane(currentCard, paneReaderURL, { pushHistory: false });
      }
      return;
    }

    var paneSummaryLink = target.closest("[data-pane-summary-link]");
    if (paneSummaryLink && target.closest("[data-reading-pane]")) {
      var summaryCards = getCards();
      var summaryIdx = getActiveCardIndex(summaryCards);
      var summaryCard = summaryIdx >= 0 ? summaryCards[summaryIdx] : null;
      if (summaryCard) {
        e.preventDefault();
        selectCard(summaryCard, { pushHistory: false });
      }
      return;
    }

    // Direct 1-click Reader View link on a desktop queue story card.
    var queueReaderLink = target.closest("[data-queue-reader]");
    if (queueReaderLink) {
      var queueCard = queueReaderLink.closest("[data-story-card]");
      var queueReaderURL = queueReaderLink.getAttribute("data-reader-url") || queueReaderLink.getAttribute("href") || "";
      if (queueCard && queueCard.getAttribute("data-removing") !== "1" && isSafeLocalURL(queueReaderURL)) {
        e.preventDefault();
        var pane = getReadingPane();
        var paneInner = pane ? pane.querySelector("[data-reading-pane-story]") : null;
        var queueStoryId = queueCard.getAttribute("data-story-id") || "";
        var alreadyReading = pane && pane.getAttribute("aria-busy") !== "true" && paneInner &&
          paneInner.getAttribute("data-reading-pane-story") === queueStoryId &&
          paneInner.getAttribute("data-reading-pane-mode") === "reader";
        if (alreadyReading) {
          selectCard(queueCard, { pushHistory: false });
        } else {
          openReaderInPane(queueCard, queueReaderURL, { pushHistory: true });
        }
      }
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
    if (!card || card.getAttribute("data-removing") === "1") {
      return;
    }
    e.preventDefault();
    selectCard(card, { pushHistory: true });
  });

  // In-place read/save toggle for both mobile story cards and desktop split-pane controls without scrolling.
  workspace.addEventListener("submit", function (e) {
    if (typeof window.fetch !== "function") {
      return;
    }
    var form = e.target;
    if (!form || !form.matches("[data-story-action-form], [data-pane-action-form]")) {
      return;
    }
    var actionURL = form.getAttribute("action") || "";
    if (!isSafeLocalURL(actionURL)) {
      return;
    }
    e.preventDefault();
    if (form.getAttribute("data-submitting") === "1") {
      return;
    }
    form.setAttribute("data-submitting", "1");

    var reqStoryId = form.getAttribute("data-story-id") || "";
    var seq = ++actionSeq;
    if (reqStoryId) {
      storyActionSeq[reqStoryId] = seq;
    }

    var submitBtn = form.querySelector('button[type="submit"]');
    if (submitBtn) {
      submitBtn.disabled = true;
    }

    var body = new URLSearchParams(new FormData(form));
    window.fetch(actionURL, {
      method: "POST",
      body: body,
      credentials: "same-origin",
      headers: {
        "Accept": "application/json",
        "X-Requested-With": "XMLHttpRequest"
      }
    })
      .then(function (res) {
        if (!res.ok) {
          throw new Error("HTTP " + res.status);
        }
        var contentType = res.headers ? (res.headers.get("Content-Type") || "") : "";
        if (contentType.toLowerCase().indexOf("application/json") === -1) {
          throw new Error("unexpected content type");
        }
        return res.json();
      })
      .then(function (data) {
        if (!data || typeof data.id !== "number") {
          throw new Error("unexpected toggle payload");
        }
        var storyId = String(data.id);
        delete paneCache[storyId];

        if (seq >= latestCountsSeq) {
          latestCountsSeq = seq;
          syncFilterCounts(data.counts);
        }

        // Ignore stale state if a newer toggle for the same story was already issued.
        if (storyActionSeq[storyId] && storyActionSeq[storyId] > seq) {
          form.removeAttribute("data-submitting");
          if (submitBtn) {
            submitBtn.disabled = false;
          }
          return;
        }
        storyActionSeq[storyId] = seq;

        var card = findCardByStoryID(storyId);
        if (card && !data.read) {
          card.removeAttribute("data-auto-read");
        }
        if (!storyMatchesActiveFilter(data)) {
          removeCardForFilter(card, storyId);
          return;
        }

        syncCardState(card, data);
        syncPaneState(storyId, data);

        form.removeAttribute("data-submitting");
        if (submitBtn) {
          submitBtn.disabled = false;
        }
      })
      .catch(function () {
        form.removeAttribute("data-submitting");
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
      var paneInner = pane.querySelector("[data-reading-pane-story]");
      var mode = paneInner ? paneInner.getAttribute("data-reading-pane-mode") : "";
      var allCards = getCards();
      var curIdx = getActiveCardIndex(allCards);
      var curCard = curIdx >= 0 ? allCards[curIdx] : null;
      if (mode === "reader" && curCard) {
        e.preventDefault();
        selectCard(curCard, { pushHistory: false });
        return;
      }
      var readerLink = pane.querySelector("[data-pane-reader-link]");
      var href = readerLink ? (readerLink.getAttribute("data-reader-url") || readerLink.getAttribute("href") || "") : (curCard ? (curCard.getAttribute("data-reader-url") || "") : "");
      if (curCard && isSafeLocalURL(href)) {
        e.preventDefault();
        openReaderInPane(curCard, href, { pushHistory: false });
      }
    }
  });

  enhanceControls();
})();
