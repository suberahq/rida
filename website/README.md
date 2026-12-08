# Rida website

The one-page site for Rida, built with [Astro](https://astro.build) as plain
static files.

```sh
npm install
npm run dev      # http://localhost:4321
npm run build    # writes the site to dist/
npm run preview  # serves dist/
```

Upload `dist/` to any static host. Screenshots come from `../docs/screenshots`
and the logo from `../assets/brand`, so update them there. The two Ask Rida
pictures are the chat panel cropped from `ask-results.png` and
`ask-saved-query.png`:

```sh
for f in ask-results ask-saved-query; do
  ffmpeg -y -i ../docs/screenshots/$f.png -vf crop=883:1500:1675:162 src/assets/$f-panel.png
done
```
