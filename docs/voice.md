# Voice input

Voice is off unless you run `jarvis voice`. It turns speech into text; it does not start, approve or cancel a desktop run. Jarvis opens no microphone and captures no screen for it, so you supply mono PCM16LE audio as a file or on stdin.

```sh
./build/jarvis voice --audio-in say.pcm --stt-url http://127.0.0.1:8000
./build/jarvis voice --audio-in say.pcm --stt-worker /path/to/worker
./build/jarvis voice --mode live --audio-in - --timeout 2m < say.pcm
```

- **Local STT (the default mode):** `--stt-url` must be a literal `127.0.0.1` or `::1` address of an OpenAI-compatible transcription server; redirects and proxies are refused. `--stt-worker` runs a program you name, with provider credentials removed from its environment. Input is limited to 16 MiB.
- **Live mode** sends the audio to Google through Gemini Live and prints each transcript as a JSON line, then the session status. The model's spoken reply is not played; only its transcript is printed. No tool is offered to the model. It needs a Gemini credential, which goes only to Google's Live host over TLS, or to a loopback address you pass with `--live-endpoint`.
- **Cost:** a live session holds $0.10 of the campaign ledger before it connects and again after each usage report. It does not start without a usable ledger, and it ends when the cap is reached. If it ends with usage the server never reported, the last hold stays charged.
- **Not verified:** live mode has been tested only against local fakes, not against the Gemini service. The default model name and the live rates are assumptions to check first.

Transcripts have known credentials removed, but not other sensitive speech such as a member's details.
