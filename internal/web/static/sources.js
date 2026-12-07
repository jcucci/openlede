(function () {
  "use strict";

  var container = document.querySelector("[data-source-catalog]");
  if (!container) {
    return;
  }

  var filterForm = container.querySelector("[data-source-filter-form]");
  var filterToolbar = container.querySelector("[data-source-filter-toolbar]");
  var filterSubmitBtn = container.querySelector("[data-source-filter-submit]");
  var searchInput = container.querySelector("[data-source-search]");
  var categorySelect = container.querySelector("[data-source-category]");
  var regionSelect = container.querySelector("[data-source-region]");
  var licenseSelect = container.querySelector("[data-source-license]");
  var clearBtn = container.querySelector("[data-source-filter-clear]");
  var countEl = container.querySelector("[data-source-count]");
  var emptyEl = container.querySelector("[data-source-empty]");
  var cards = Array.prototype.slice.call(container.querySelectorAll("[data-source-card]"));

  var isServerFiltered = filterForm && filterForm.getAttribute("data-server-filtered") === "1";

  if (filterToolbar) {
    filterToolbar.hidden = false;
  }

  // Only switch to instant client-side filtering when all cards are present in the DOM
  // (i.e. no server-side query filter narrowed the rendered list).
  if (!isServerFiltered && cards.length > 0) {
    if (filterSubmitBtn) {
      filterSubmitBtn.hidden = true;
    }

    var applyFilter = function () {
      var q = searchInput ? searchInput.value.trim().toLowerCase() : "";
      var cat = categorySelect ? categorySelect.value.trim().toLowerCase() : "";
      var reg = regionSelect ? regionSelect.value.trim().toLowerCase() : "";
      var lic = licenseSelect ? licenseSelect.value.trim().toLowerCase() : "";
      var visible = 0;

      cards.forEach(function (card) {
        var cardCat = (card.getAttribute("data-category") || "").toLowerCase();
        var cardReg = (card.getAttribute("data-region") || "").toLowerCase();
        var cardLic = (card.getAttribute("data-license-type") || "").toLowerCase();
        var cardText = (card.getAttribute("data-search-text") || "").toLowerCase();

        var ok = true;
        if (cat && cardCat !== cat) {
          ok = false;
        }
        if (ok && reg && cardReg !== reg) {
          ok = false;
        }
        if (ok && lic && cardLic !== lic) {
          ok = false;
        }
        if (ok && q && cardText.indexOf(q) === -1) {
          ok = false;
        }

        card.hidden = !ok;
        if (ok) {
          visible++;
        }
      });

      if (countEl) {
        countEl.textContent = "Showing " + visible + " of " + cards.length + " curated sources";
      }
      if (emptyEl) {
        emptyEl.hidden = visible > 0;
      }
      if (clearBtn) {
        clearBtn.hidden = !(q || cat || reg || lic);
      }
    };

    if (filterForm) {
      filterForm.addEventListener("submit", function (e) {
        e.preventDefault();
        applyFilter();
      });
    }
    if (searchInput) {
      searchInput.addEventListener("input", applyFilter);
    }
    if (categorySelect) {
      categorySelect.addEventListener("change", applyFilter);
    }
    if (regionSelect) {
      regionSelect.addEventListener("change", applyFilter);
    }
    if (licenseSelect) {
      licenseSelect.addEventListener("change", applyFilter);
    }
    if (clearBtn) {
      clearBtn.addEventListener("click", function () {
        if (searchInput) searchInput.value = "";
        if (categorySelect) categorySelect.value = "";
        if (regionSelect) regionSelect.value = "";
        if (licenseSelect) licenseSelect.value = "";
        applyFilter();
      });
    }
    applyFilter();
  }

  // Onboarding Step 2 multi-select summary and bulk controls.
  var onboardingForm = document.querySelector("[data-onboarding-sources-form]");
  if (!onboardingForm) {
    return;
  }

  var checkboxes = Array.prototype.slice.call(onboardingForm.querySelectorAll("[data-source-checkbox]"));
  var summaryEl = onboardingForm.querySelector("[data-sources-selection-summary]");
  var saveBtn = onboardingForm.querySelector("[data-sources-save-btn]");
  var recActions = onboardingForm.querySelector("[data-recommended-actions]");
  var selectRecBtn = onboardingForm.querySelector("[data-select-recommended]");
  var clearAllBtn = onboardingForm.querySelector("[data-clear-sources]");

  if (recActions) {
    recActions.hidden = false;
  }

  function updateSelectionSummary() {
    var selectedCount = 0;
    checkboxes.forEach(function (cb) {
      if (!cb.disabled && cb.checked) {
        selectedCount++;
      }
    });

    if (summaryEl) {
      if (selectedCount === 0) {
        summaryEl.textContent = "No new sources selected — click Finish to keep your current sources, or check any feeds above.";
      } else {
        summaryEl.textContent = selectedCount + (selectedCount === 1 ? " paywall-free source" : " paywall-free sources") + " ready to add.";
      }
    }
    if (saveBtn) {
      if (selectedCount > 0) {
        saveBtn.textContent = "Add " + selectedCount + (selectedCount === 1 ? " Source" : " Sources") + " & Finish";
      } else {
        saveBtn.textContent = "Finish Onboarding";
      }
    }
  }

  checkboxes.forEach(function (cb) {
    if (!cb.disabled) {
      cb.addEventListener("change", updateSelectionSummary);
    }
  });

  if (selectRecBtn) {
    selectRecBtn.addEventListener("click", function () {
      checkboxes.forEach(function (cb) {
        if (!cb.disabled && cb.getAttribute("data-recommended") === "1") {
          cb.checked = true;
        }
      });
      updateSelectionSummary();
    });
  }

  if (clearAllBtn) {
    clearAllBtn.addEventListener("click", function () {
      checkboxes.forEach(function (cb) {
        if (!cb.disabled) {
          cb.checked = false;
        }
      });
      updateSelectionSummary();
    });
  }

  updateSelectionSummary();
})();
