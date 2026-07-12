"""LoRA DPO training for Qwen2.5 trajectory preference pairs."""

import argparse
import os

from datasets import Dataset, load_dataset
from peft import LoraConfig
from trl import DPOConfig, DPOTrainer


DEFAULT_DATA_PATH = "~/.daimon/dpo/canary-qwen25-7b-504.jsonl"
DEFAULT_MODEL = "Qwen/Qwen2.5-7B-Instruct"
DEFAULT_OUTPUT_DIR = "train/out/dpo-qwen25-7b"
SMOKE_MODEL = "trl-internal-testing/tiny-Qwen2ForCausalLM-2.5"
SMOKE_SAMPLE_COUNT = 8
SMOKE_MAX_STEPS = 2
# Preserves every chosen response while trimming only the rejected long-tail noise.
MAX_LENGTH = 1536
LORA_R = 32
LORA_ALPHA = 16
LORA_DROPOUT = 0.05
LORA_TARGET_MODULES = [
    "q_proj",
    "k_proj",
    "v_proj",
    "o_proj",
    "gate_proj",
    "up_proj",
    "down_proj",
]
DEFAULT_EPOCHS = 1
DEFAULT_BATCH_SIZE = 1
DEFAULT_GRAD_ACCUM = 8
DEFAULT_LEARNING_RATE = 5.0e-6
DEFAULT_BETA = 0.1
DEFAULT_LOGGING_STEPS = 1
VALIDATION_FRACTION = 0.1
SPLIT_SEED = 42


def parse_args() -> argparse.Namespace:
    """Parse command-line training options."""
    parser = argparse.ArgumentParser(
        description="DPO-align Qwen2.5-7B-Instruct on Daimon trajectory pairs."
    )
    parser.add_argument("--data", default=DEFAULT_DATA_PATH)
    parser.add_argument("--model", default=DEFAULT_MODEL)
    parser.add_argument("--output-dir", default=DEFAULT_OUTPUT_DIR)
    parser.add_argument("--epochs", type=int, default=DEFAULT_EPOCHS)
    parser.add_argument("--batch-size", type=int, default=DEFAULT_BATCH_SIZE)
    parser.add_argument("--grad-accum", type=int, default=DEFAULT_GRAD_ACCUM)
    parser.add_argument("--lr", type=float, default=DEFAULT_LEARNING_RATE)
    parser.add_argument("--beta", type=float, default=DEFAULT_BETA)
    parser.add_argument(
        "--smoke",
        action="store_true",
        help="Run two CPU-only steps with a tiny Qwen2 model and eight pairs.",
    )
    return parser.parse_args()


def load_pairs(data_path: str, limit: int | None = None) -> Dataset:
    """Load standard prompt/chosen/rejected JSONL preference pairs."""
    dataset = load_dataset("json", data_files=data_path, split="train")
    if limit is not None:
        dataset = dataset.select(range(min(limit, len(dataset))))
    return dataset


def build_peft_config() -> LoraConfig:
    """Build the Qwen2.5 LoRA adapter configuration."""
    return LoraConfig(
        r=LORA_R,
        lora_alpha=LORA_ALPHA,
        lora_dropout=LORA_DROPOUT,
        bias="none",
        task_type="CAUSAL_LM",
        target_modules=LORA_TARGET_MODULES,
    )


def build_dpo_config(args: argparse.Namespace) -> DPOConfig:
    """Build GPU training arguments or their CPU smoke-test overrides."""
    batch_size = 1 if args.smoke else args.batch_size
    grad_accum = 1 if args.smoke else args.grad_accum
    gpu_kwargs = (
        {
            "model_init_kwargs": {"dtype": "bfloat16"},
            "gradient_checkpointing": True,
        }
        if not args.smoke
        else {}
    )
    return DPOConfig(
        output_dir=os.path.expanduser(args.output_dir),
        beta=args.beta,
        learning_rate=args.lr,
        num_train_epochs=args.epochs,
        per_device_train_batch_size=batch_size,
        gradient_accumulation_steps=grad_accum,
        max_length=MAX_LENGTH,
        max_steps=SMOKE_MAX_STEPS if args.smoke else -1,
        bf16=not args.smoke,
        use_cpu=args.smoke,
        logging_steps=DEFAULT_LOGGING_STEPS,
        save_strategy="epoch",
        eval_strategy="no" if args.smoke else "epoch",
        report_to=[],
        **gpu_kwargs,
    )


def main() -> None:
    """Load preference pairs, train the adapter, and save it."""
    args = parse_args()
    data_path = os.path.expanduser(args.data)
    limit = SMOKE_SAMPLE_COUNT if args.smoke else None
    dataset = load_pairs(data_path, limit)
    eval_kwargs = {}
    if not args.smoke:
        split = dataset.train_test_split(
            test_size=VALIDATION_FRACTION,
            seed=SPLIT_SEED,
        )
        dataset = split["train"]
        eval_kwargs["eval_dataset"] = split["test"]
    training_args = build_dpo_config(args)
    model_name_or_path = SMOKE_MODEL if args.smoke else args.model
    trainer = DPOTrainer(
        model=model_name_or_path,
        args=training_args,
        train_dataset=dataset,
        peft_config=build_peft_config(),
        **eval_kwargs,
    )
    trainer.train()
    trainer.save_model(training_args.output_dir)
    print(f"Adapter saved to {training_args.output_dir}")


if __name__ == "__main__":
    main()
