// Day or night, shared with gascity.com.
//
// Pages follow the visitor's device until they pick day or night. The design
// system keeps that choice in the gc_theme cookie on gascity.com
// (@gascity/tokens/theme). Mintlify keeps its own copy in localStorage and
// follows the storage event, so this keeps the two in step. It also adds the
// website's one day/night button beside Mintlify's own theme controls, which
// custom.css then hides.
(() => {
  const KEY = "isDarkMode";
  const root = document.documentElement;

  const shown = () => (root.classList.contains("dark") ? "dark" : "light");

  const saved = () => {
    try {
      return (/(?:^|; )gc_theme=(light|dark)(?:;|$)/.exec(document.cookie) || [])[1];
    } catch {
      return undefined;
    }
  };

  const save = (theme) => {
    const { hostname, protocol } = location;
    try {
      document.cookie = [
        `gc_theme=${theme}`,
        "path=/",
        "max-age=31536000",
        "samesite=lax",
        ...(hostname.endsWith(".gascity.com") ? ["domain=gascity.com"] : []),
        ...(protocol === "https:" ? ["secure"] : []),
      ].join("; ");
    } catch {
      // Cookies are blocked: Mintlify still remembers the choice for this site.
    }
  };

  const show = (theme) => {
    try {
      const oldValue = localStorage.getItem(KEY);
      if (oldValue === theme && shown() === theme) return;
      localStorage.setItem(KEY, theme);
      dispatchEvent(
        new StorageEvent("storage", { key: KEY, oldValue, newValue: theme, storageArea: localStorage }),
      );
    } catch {
      // Storage is blocked: the class below still switches this page.
    }
    root.classList.remove("light", "dark");
    root.classList.add(theme);
  };

  // The website's icons (SiteHeader.astro). custom.css shows the one a click gives.
  const ICONS =
    '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
    '<g data-icon="dark"><path d="M20 14.5A8.5 8.5 0 0 1 9.5 4 8.5 8.5 0 1 0 20 14.5Z"/></g>' +
    '<g data-icon="light"><circle cx="12" cy="12" r="4"/><path d="M12 2.5v2M12 19.5v2M2.5 12h2M19.5 12h2M5.3 5.3l1.4 1.4M17.3 17.3l1.4 1.4M18.7 5.3l-1.4 1.4M6.7 17.3l-1.4 1.4"/></g>' +
    "</svg>";

  const mark = () => {
    const text = shown() === "dark" ? "Switch to day" : "Switch to night";
    for (const button of document.querySelectorAll(".theme-toggle")) {
      if (button.title === text) continue;
      button.title = text;
      button.setAttribute("aria-label", text);
    }
  };

  const follow = () => {
    const theme = saved();
    if (theme) show(theme);
    mark();
  };

  const addButtons = () => {
    const controls = [
      document.getElementById("theme-preference-menu-trigger"),
      document.querySelector('[aria-label="Switch to system theme"]')?.parentElement,
    ];
    for (const control of controls) {
      if (!control || control.nextElementSibling?.matches(".theme-toggle")) continue;
      // Adding to the page before React has taken it over would break hydration.
      if (!Object.keys(control).some((key) => key.startsWith("__react"))) continue;
      const button = document.createElement("button");
      button.type = "button";
      button.className = "theme-toggle";
      button.innerHTML = ICONS;
      button.addEventListener("click", () => {
        const theme = shown() === "dark" ? "light" : "dark";
        save(theme);
        show(theme);
        mark();
      });
      control.after(button);
    }
    mark();
  };

  // The class changes with the device, and with Mintlify's own controls, which
  // still work until the button is added.
  new MutationObserver(() => {
    const picked = root.dataset.themePreference;
    if ((picked === "light" || picked === "dark") && picked === shown() && picked !== saved()) save(picked);
    mark();
  }).observe(root, { attributes: true, attributeFilter: ["class", "data-theme-preference"] });

  // Cheap when the buttons are already there. Adds one when the phone drawer opens,
  // and restores the header's if React redraws it.
  setInterval(addButtons, 250);
  document.addEventListener("visibilitychange", follow);
  addEventListener("load", follow);
  follow();
})();
