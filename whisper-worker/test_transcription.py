import os
import unittest
from unittest.mock import Mock, patch

import transcription as speech


class TranscriptionTests(unittest.TestCase):
    def test_sizing_accounts_for_ram_and_gpu_budget(self):
        self.assertEqual(speech.choose_size(12, 8), "large-v3-turbo")
        self.assertEqual(speech.choose_size(9, 2.8), "small")
        self.assertEqual(speech.choose_size(3, 8), "base")
        self.assertEqual(speech.choose_size(9, 1), "tiny")
        self.assertEqual(speech.choose_size(12), "small")
        with self.assertRaises(MemoryError):
            speech.choose_size(0.5)

    @patch.dict(os.environ, WHISPER_MODEL="base", WHISPER_LANGUAGE="auto")
    @patch("transcription.accelerator", return_value=("cuda", "cuda", 6))
    @patch("transcription.audio_samples")
    @patch("transcription.load_model")
    def test_failed_gpu_inference_reuses_cpu_model(self, load, samples, gpu):
        load.side_effect = [Mock(side_effect=RuntimeError("CUDA unavailable")), Mock(return_value="Olá")]
        engine = speech.Engine()
        self.assertEqual(engine.run("one")["transcription"], "Olá")
        self.assertEqual(engine.run("two")["whisper_backend"], "cpu")
        self.assertEqual(load.call_count, 2)
        load.assert_called_with("cpu", "cpu", "base", None)
