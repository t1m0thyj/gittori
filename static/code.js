// Colors the file being viewed. Without this the page still shows plain text.
const code = document.querySelector("code[data-lang]");
if (code && hljs.getLanguage(code.dataset.lang)) {
  code.className = "language-" + code.dataset.lang;
  hljs.highlightElement(code);
}
