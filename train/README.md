# Daimon DPO training

This directory trains a LoRA adapter for Qwen2.5-7B-Instruct with TRL DPO.
The preference pairs come from successful and failed Daimon canary trajectories
sampled on-policy from Qwen2.5-7B.

## Environment

Use Python 3.11. For example:

```bash
python3.11 -m venv train/.venv
source train/.venv/bin/activate
pip install -r train/requirements.txt
```

For GPU training, install the PyTorch build matching the machine's CUDA version
instead of the CPU/default wheel in `requirements.txt`.

## CPU smoke test

The smoke test uses a tiny Qwen2 model, the first eight preference pairs, and
two training steps:

```bash
python train/dpo_train.py --smoke
```

## GPU training

The defaults target Qwen2.5-7B-Instruct and the 504-pair canary dataset. A
roughly 24 GB AutoDL GPU is suitable for this LoRA run:

```bash
python train/dpo_train.py \
  --data ~/.daimon/dpo/canary-qwen25-7b-504.jsonl \
  --output-dir train/out/dpo-qwen25-7b \
  --epochs 1 \
  --batch-size 1 \
  --grad-accum 8
```

Real (non-`--smoke`) runs automatically: load the base model in bfloat16
(FP32 would OOM a 24 GB card), enable gradient checkpointing, cap sequences at
1536 tokens (keeps every `chosen`, trims only rejected long-tail noise), and
hold out 10% of pairs as an evaluation split so per-epoch reward accuracy shows
whether the adapter actually learned before you trust it.

If the first steps OOM on 24 GB, lower `--batch-size`/`--grad-accum` effective
memory, enable FlashAttention, or use a larger card. Do a short peak-memory
check on a few real-length samples before committing a long run.
