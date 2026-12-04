// Opens a Mermaid diagram in a full-window lightbox when it is clicked.
//
// Hextra renders every ```mermaid block as <pre class="mermaid"> and lets
// mermaid.js replace its contents with an <svg>; it re-renders the same
// element when the colour theme toggles. So this attaches nothing to the
// SVG itself: a delegated click handler finds the <pre> and clones whatever
// SVG it holds at that moment. The clone loses mermaid's pinned width and
// max-width so its viewBox scales to the stage, which is sized to the
// viewport by assets/css/custom.css.
(function () {
  "use strict";

  var overlay, stage, closeButton, lastFocus;

  function build() {
    overlay = document.createElement("div");
    overlay.className = "lv-lightbox";
    overlay.setAttribute("role", "dialog");
    overlay.setAttribute("aria-modal", "true");
    overlay.setAttribute("aria-label", "Enlarged diagram");
    overlay.hidden = true;

    closeButton = document.createElement("button");
    closeButton.type = "button";
    closeButton.className = "lv-lightbox-close";
    closeButton.setAttribute("aria-label", "Close");
    closeButton.textContent = "×";

    stage = document.createElement("div");
    stage.className = "lv-lightbox-stage";

    var hint = document.createElement("p");
    hint.className = "lv-lightbox-hint";
    hint.textContent = "Click anywhere or press Esc to close";

    overlay.appendChild(closeButton);
    overlay.appendChild(stage);
    overlay.appendChild(hint);
    document.body.appendChild(overlay);

    // Any click inside the overlay closes it, the diagram included: there
    // is nothing to interact with once it is enlarged.
    overlay.addEventListener("click", close);
    document.addEventListener("keydown", function (event) {
      if (event.key === "Escape" && !overlay.hidden) {
        close();
      }
    });
  }

  function open(svg) {
    if (!overlay) {
      build();
    }
    var clone = svg.cloneNode(true);
    clone.removeAttribute("width");
    clone.removeAttribute("height");
    clone.style.maxWidth = "none";
    clone.style.width = "100%";
    clone.style.height = "100%";
    clone.setAttribute("preserveAspectRatio", "xMidYMid meet");

    while (stage.firstChild) {
      stage.removeChild(stage.firstChild);
    }
    stage.appendChild(clone);

    lastFocus = document.activeElement;
    overlay.hidden = false;
    document.body.classList.add("lv-lightbox-open");
    closeButton.focus();
  }

  function close() {
    overlay.hidden = true;
    while (stage.firstChild) {
      stage.removeChild(stage.firstChild);
    }
    document.body.classList.remove("lv-lightbox-open");
    if (lastFocus && typeof lastFocus.focus === "function") {
      lastFocus.focus();
    }
  }

  function diagramFor(target) {
    var pre = target && target.closest ? target.closest("pre.mermaid") : null;
    return pre ? pre.querySelector("svg") : null;
  }

  document.addEventListener("click", function (event) {
    var svg = diagramFor(event.target);
    if (svg) {
      event.preventDefault();
      open(svg);
    }
  });

  // Keyboard access: the <pre> becomes focusable and Enter or Space opens it.
  // Attributes on the <pre> survive mermaid's theme re-render, which only
  // replaces its innerHTML.
  function decorate() {
    var diagrams = document.querySelectorAll("pre.mermaid");
    for (var i = 0; i < diagrams.length; i++) {
      var pre = diagrams[i];
      if (pre.dataset.lightbox) {
        continue;
      }
      pre.dataset.lightbox = "true";
      pre.tabIndex = 0;
      pre.title = "Click to enlarge";
      pre.addEventListener("keydown", function (event) {
        if (event.key !== "Enter" && event.key !== " ") {
          return;
        }
        var svg = diagramFor(event.currentTarget);
        if (svg) {
          event.preventDefault();
          open(svg);
        }
      });
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", decorate);
  } else {
    decorate();
  }
})();
