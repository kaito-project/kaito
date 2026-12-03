# KAITO Documentation

This directory holds the content of the KAITO documentation site: `docs/`, `versioned_docs/`, `versioned_sidebars/`, `versions.json`, `sidebars.js`, and `static/`.

The site is built with [Docusaurus](https://docusaurus.io/) and published at <https://kaito-project.github.io/kaito.sh/> by [kaito-project/kaito.sh](https://github.com/kaito-project/kaito.sh), which owns the Docusaurus tooling (`package.json`, `yarn.lock`, `docusaurus.config.js`, `babel.config.js`, `src/`). That repository rebuilds the site hourly from the `main` branch here.

## Local preview

Copy the tooling into this directory, then run Docusaurus. The copied files are ignored by git.

```bash
git clone https://github.com/kaito-project/kaito.sh /tmp/kaito.sh
cd website
cp -R /tmp/kaito.sh/package.json /tmp/kaito.sh/yarn.lock /tmp/kaito.sh/docusaurus.config.js /tmp/kaito.sh/babel.config.js /tmp/kaito.sh/src .
yarn install --frozen-lockfile
yarn start
```

Run `yarn build` to check for broken links before opening a pull request. The `docs-build` workflow runs the same build on pull requests that change this directory.
