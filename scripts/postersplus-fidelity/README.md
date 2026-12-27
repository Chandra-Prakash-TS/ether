# Comparing imported PostersPlus designs with the original

PostersPlus runs here as a black box: settings in, picture out. Its source is
never read, copied or imported; only its public documentation, its running
program and its pictures are used. It has no way out to the internet and needs
no keys, since `fixture_server.py` answers in place of the services it asks,
with the art, logos and facts of `titles.json`.

On a machine with Docker, in a copy of this folder:

1. Put `<art>-wide.png` (1000x563), `<art>-tall.png` (500x750) and
   `<art>-logo.png` in `art/` for every `art` in `titles.json`. Pictures at the
   size of the poster keep scaling out of the comparison.
2. `./up.sh`
3. `docker exec posters-look-fake python /rig/render.py` draws every design of
   `designs.json` into `out/`.
4. `./up.sh down` removes the containers and their network.

Then, in the repository, with those pictures as `ref/<id>.png`:

    ETHER_POSTERPLUS_FIDELITY=<dir> go test ./internal/overlays -run PostersPlusFidelity -v

`<dir>` holds `designs.json`, `titles.json`, `art/` and `ref/`; the run adds
`ours/`, `diff/` and `scores.json`. The numbers find what to look at. Whether a
design looks the same is decided by looking.
