(() => {
  const route = document.getElementById("route");
  if (route) {
    route.textContent = location.pathname;
  }
  document.querySelectorAll("a[href^='/']").forEach((link) => {
    link.addEventListener("click", (event) => {
      if (link.getAttribute("href").includes(".")) return;
      event.preventDefault();
      history.pushState({}, "", link.getAttribute("href"));
      if (route) route.textContent = location.pathname;
    });
  });
  window.addEventListener("popstate", () => {
    if (route) route.textContent = location.pathname;
  });
})();
