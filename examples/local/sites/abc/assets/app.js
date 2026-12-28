(() => {
  const clock = document.getElementById("clock");
  if (clock) {
    clock.textContent = new Date().toLocaleString();
  }
  console.info("Kheya demo asset loaded:", location.pathname);
})();
