// Applies the checkboxes and the account right away. Without this the Filter
// button does it.
document.querySelector(".filters").addEventListener("change", (event) => {
  if (event.target.matches("[type=checkbox], select")) event.currentTarget.submit();
});
