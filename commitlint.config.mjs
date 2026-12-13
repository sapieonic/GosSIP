// Conventional Commits (https://www.conventionalcommits.org) for every commit message,
// checked locally by the Husky commit-msg hook and in CI (.github/workflows/commitlint.yml).
// The type decides the next version (.releaserc.json): feat -> minor, a `!` or a
// BREAKING CHANGE footer -> major, every other type -> patch.
export default {
  extends: ['@commitlint/config-conventional'],
  rules: {
    // Bodies and footers carry URLs and trailers (Co-Authored-By, links) that run long.
    'body-max-line-length': [0],
    'footer-max-line-length': [0],
  },
};
