// Runs before the page is drawn, so the chosen theme never flashes. Without
// this the page uses the default from the settings and the button stays hidden.
const system = matchMedia("(prefers-color-scheme: dark)");
const root = document.documentElement;
const defaultTheme = () => root.dataset.default || (system.matches ? "dark" : "light");

function apply() {
  root.dataset.theme = localStorage.getItem("theme") || defaultTheme();
}
root.classList.add("js");
apply();
system.addEventListener("change", apply);
window.addEventListener("storage", apply); // changed in another tab

document.addEventListener("click", (event) => {
  if (!event.target.closest(".theme")) return;
  const next = root.dataset.theme === "dark" ? "light" : "dark";
  // Switching back to the default goes back to following it.
  if (next === defaultTheme()) localStorage.removeItem("theme");
  else localStorage.setItem("theme", next);
  apply();
});

// A newly chosen default should be visible here right away.
document.addEventListener("submit", (event) => {
  if (event.submitter?.name === "theme") localStorage.removeItem("theme");
});
