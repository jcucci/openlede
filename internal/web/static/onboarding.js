(function () {
  "use strict";

  var form = document.querySelector("[data-catalog-form]");
  if (!form) {
    return;
  }

  var toolbar = form.querySelector("[data-catalog-toolbar]");
  var filterInput = form.querySelector("[data-catalog-filter]");
  var expandAllBtn = form.querySelector("[data-expand-all]");
  var collapseAllBtn = form.querySelector("[data-collapse-all]");
  var reviewSection = form.querySelector("[data-live-review]");
  var reviewList = form.querySelector("[data-live-review-list]");
  var selectionSummary = form.querySelector("[data-selection-summary]");
  var saveBtn = form.querySelector("[data-save-btn]");
  var customNameInput = form.querySelector("#custom_name");

  if (toolbar) {
    toolbar.hidden = false;
  }

  var nodeInputs = Array.prototype.slice.call(form.querySelectorAll("[data-catalog-node]"));
  var nodesByPath = Object.create(null);
  var orderedPaths = [];

  nodeInputs.forEach(function (input) {
    var path = input.getAttribute("data-path") || "";
    if (!path) {
      return;
    }
    orderedPaths.push(path);
    nodesByPath[path] = {
      input: input,
      path: path,
      parentPath: input.getAttribute("data-parent-path") || "",
      slugPath: input.getAttribute("data-slug-path") || "",
      name: input.getAttribute("data-name") || path,
      weight: input.getAttribute("data-weight") || "1.0",
      keywords: input.getAttribute("data-keywords") || "",
      exclude: input.getAttribute("data-exclude") || "",
      alreadyAdded: input.getAttribute("data-already-added") === "1"
    };
  });

  // Preserve user-edited keywords/exclude values across selection toggles.
  var kwDrafts = Object.create(null);
  var exDrafts = Object.create(null);

  function resolveSelection() {
    var explicit = Object.create(null);
    var included = Object.create(null);

    orderedPaths.forEach(function (path) {
      var node = nodesByPath[path];
      if (!node.alreadyAdded && node.input.checked) {
        explicit[path] = true;
        included[path] = true;
        var parent = node.parentPath;
        while (parent && nodesByPath[parent]) {
          included[parent] = true;
          parent = nodesByPath[parent].parentPath;
        }
      }
    });

    var items = [];
    orderedPaths.forEach(function (path) {
      if (included[path]) {
        items.push({
          node: nodesByPath[path],
          explicit: !!explicit[path]
        });
      }
    });
    return items;
  }

  function createPill(text, extraClass) {
    var span = document.createElement("span");
    span.className = extraClass ? "pill " + extraClass : "pill";
    span.textContent = text;
    return span;
  }

  function renderReview() {
    var items = resolveSelection();
    var newCount = 0;
    var autoParentCount = 0;

    if (reviewList) {
      reviewList.textContent = "";
      items.forEach(function (entry) {
        var node = entry.node;
        if (!node.alreadyAdded) {
          newCount++;
          if (!entry.explicit) {
            autoParentCount++;
          }
        }

        var row = document.createElement("div");
        row.className = "review-item" + (node.alreadyAdded ? " is-existing" : "");

        var header = document.createElement("div");
        header.className = "review-item-header";

        var title = document.createElement("strong");
        title.textContent = node.path;
        header.appendChild(title);

        var badges = document.createElement("div");
        badges.className = "review-item-badges";
        if (node.alreadyAdded) {
          badges.appendChild(createPill("Already added", "open-copy"));
        } else if (!entry.explicit) {
          badges.appendChild(createPill("Auto-included parent", ""));
        } else {
          badges.appendChild(createPill("Selected", "active"));
        }
        badges.appendChild(createPill("Weight " + Number(node.weight).toFixed(1), ""));
        header.appendChild(badges);
        row.appendChild(header);

        if (node.alreadyAdded) {
          var note = document.createElement("p");
          note.className = "form-hint";
          note.textContent = "Already configured — existing parent will be reused automatically.";
          row.appendChild(note);
        } else {
          var fields = document.createElement("div");
          fields.className = "form-grid review-fields";

          var kwCol = document.createElement("div");
          var kwId = "live-kw-" + node.slugPath;
          var kwLabel = document.createElement("label");
          kwLabel.setAttribute("for", kwId);
          kwLabel.textContent = "Keywords (comma-separated)";
          var kwInput = document.createElement("input");
          kwInput.id = kwId;
          kwInput.type = "text";
          kwInput.name = "keywords:" + node.slugPath;
          kwInput.required = true;
          kwInput.value = Object.prototype.hasOwnProperty.call(kwDrafts, node.slugPath)
            ? kwDrafts[node.slugPath]
            : node.keywords;
          kwInput.addEventListener("input", function () {
            kwDrafts[node.slugPath] = kwInput.value;
          });
          kwCol.appendChild(kwLabel);
          kwCol.appendChild(kwInput);

          var exCol = document.createElement("div");
          var exId = "live-ex-" + node.slugPath;
          var exLabel = document.createElement("label");
          exLabel.setAttribute("for", exId);
          exLabel.textContent = "Exclude Keywords (optional)";
          var exInput = document.createElement("input");
          exInput.id = exId;
          exInput.type = "text";
          exInput.name = "exclude:" + node.slugPath;
          exInput.placeholder = "Optional terms to filter out";
          exInput.value = Object.prototype.hasOwnProperty.call(exDrafts, node.slugPath)
            ? exDrafts[node.slugPath]
            : node.exclude;
          exInput.addEventListener("input", function () {
            exDrafts[node.slugPath] = exInput.value;
          });
          exCol.appendChild(exLabel);
          exCol.appendChild(exInput);

          fields.appendChild(kwCol);
          fields.appendChild(exCol);
          row.appendChild(fields);
        }

        reviewList.appendChild(row);
      });
    }

    if (reviewSection) {
      reviewSection.hidden = items.length === 0;
    }

    var hasCustom = !!(customNameInput && customNameInput.value.trim() !== "");
    var totalToCreate = newCount + (hasCustom ? 1 : 0);

    if (selectionSummary) {
      if (totalToCreate === 0) {
        selectionSummary.textContent = "Select one or more topics above (or add a custom interest), then save in one click.";
      } else {
        var msg = totalToCreate + (totalToCreate === 1 ? " new interest" : " new interests") + " ready to save";
        if (autoParentCount > 0) {
          msg += " (including " + autoParentCount + (autoParentCount === 1 ? " auto-included parent" : " auto-included parents") + ")";
        }
        msg += ".";
        selectionSummary.textContent = msg;
      }
    }

    if (saveBtn) {
      var isOnboarding = saveBtn.getAttribute("data-is-onboarding") === "1";
      if (totalToCreate > 0) {
        if (isOnboarding) {
          saveBtn.textContent = "Save " + totalToCreate + (totalToCreate === 1 ? " Interest" : " Interests") + " & Continue";
        } else {
          saveBtn.textContent = "Save " + totalToCreate + (totalToCreate === 1 ? " Interest" : " Interests");
        }
      } else {
        saveBtn.textContent = isOnboarding ? "Save & Continue to Sources" : "Save Selected Interests";
      }
    }
  }

  nodeInputs.forEach(function (input) {
    if (!input.disabled) {
      input.addEventListener("change", renderReview);
    }
  });

  if (customNameInput) {
    customNameInput.addEventListener("input", renderReview);
  }

  var categoryCards = Array.prototype.slice.call(form.querySelectorAll("[data-category-card]"));
  if (expandAllBtn) {
    expandAllBtn.addEventListener("click", function () {
      categoryCards.forEach(function (details) {
        details.open = true;
      });
      form.querySelectorAll(".catalog-subtopic").forEach(function (sub) {
        sub.open = true;
      });
    });
  }
  if (collapseAllBtn) {
    collapseAllBtn.addEventListener("click", function () {
      categoryCards.forEach(function (details) {
        details.open = false;
      });
      form.querySelectorAll(".catalog-subtopic").forEach(function (sub) {
        sub.open = false;
      });
    });
  }

  if (filterInput) {
    filterInput.addEventListener("input", function () {
      var q = filterInput.value.trim().toLowerCase();
      categoryCards.forEach(function (card) {
        var rootOpt = card.querySelector(".catalog-root-option");
        var rootMatch = !q || (rootOpt && (rootOpt.getAttribute("data-search-text") || "").toLowerCase().indexOf(q) !== -1);
        var branches = Array.prototype.slice.call(card.querySelectorAll(".catalog-branch"));
        var anyBranchMatch = false;

        branches.forEach(function (branch) {
          var parentText = (branch.getAttribute("data-parent-search-text") || "").toLowerCase();
          var parentMatch = !q || rootMatch || parentText.indexOf(q) !== -1;
          var sub = branch.querySelector(".catalog-subtopic");
          var leafNodes = sub ? Array.prototype.slice.call(sub.querySelectorAll(".catalog-chip-leaf")) : [];
          var anyLeafMatch = false;

          leafNodes.forEach(function (leaf) {
            var leafText = (leaf.getAttribute("data-search-text") || "").toLowerCase();
            var leafHit = !q || parentMatch || leafText.indexOf(q) !== -1;
            leaf.hidden = !leafHit;
            if (q && leafText.indexOf(q) !== -1) {
              anyLeafMatch = true;
            }
          });

          var matched = parentMatch || anyLeafMatch;
          branch.hidden = !matched;
          if (matched) {
            anyBranchMatch = true;
            if (q && sub && anyLeafMatch) {
              sub.open = true;
            }
          }
        });

        var showCard = !q || rootMatch || anyBranchMatch;
        card.hidden = !showCard;
        if (q && showCard) {
          card.open = true;
        }
      });
    });
  }

  renderReview();
})();
