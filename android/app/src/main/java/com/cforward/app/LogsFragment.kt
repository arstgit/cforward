package com.cforward.app

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.view.View
import android.widget.Toast
import androidx.fragment.app.Fragment
import androidx.fragment.app.activityViewModels
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.repeatOnLifecycle
import com.cforward.app.databinding.FragmentLogsBinding
import kotlinx.coroutines.launch
import java.io.File

/** Log tab: tail of cforward.log with copy / share / clear actions. */
class LogsFragment : Fragment(R.layout.fragment_logs) {

    private var _binding: FragmentLogsBinding? = null
    private val binding get() = _binding!!
    private val vm: MainViewModel by activityViewModels()

    override fun onViewCreated(view: View, savedInstanceState: Bundle?) {
        _binding = FragmentLogsBinding.bind(view)

        binding.btnCopy.setOnClickListener { copyLog() }
        binding.btnShare.setOnClickListener { shareLog() }
        binding.btnClear.setOnClickListener { clearLog() }

        viewLifecycleOwner.lifecycleScope.launch {
            viewLifecycleOwner.repeatOnLifecycle(Lifecycle.State.STARTED) {
                vm.state.collect { renderLog(it.logTail) }
            }
        }
    }

    override fun onDestroyView() {
        super.onDestroyView()
        _binding = null
    }

    private fun renderLog(tail: String) {
        if (binding.logText.hasSelection()) return // don't disturb copying
        val text = tail.ifEmpty { getString(R.string.log_empty) }
        if (text == binding.logText.text.toString()) return

        val sv = binding.logScroll
        val atBottom = sv.scrollY + sv.height >= binding.logText.height - 24
        binding.logText.text = text
        if (atBottom) sv.post { sv.fullScroll(View.FOCUS_DOWN) }
    }

    private fun copyLog() {
        val cm = requireContext().getSystemService(ClipboardManager::class.java)
        cm.setPrimaryClip(ClipData.newPlainText("cforward", binding.logText.text))
        toast(getString(R.string.logs_copied))
    }

    private fun shareLog() {
        val body = logTailFile()
        val send = Intent(Intent.ACTION_SEND).apply {
            type = "text/plain"
            putExtra(Intent.EXTRA_SUBJECT, getString(R.string.share_subject))
            putExtra(Intent.EXTRA_TEXT, body)
        }
        startActivity(Intent.createChooser(send, getString(R.string.share_chooser)))
    }

    private fun clearLog() {
        runCatching { File(requireContext().filesDir, "cforward.log").writeText("") }
        binding.logText.text = getString(R.string.log_empty)
        toast(getString(R.string.logs_cleared))
    }

    private fun logTailFile(): String {
        val log = File(requireContext().filesDir, "cforward.log")
        if (!log.exists()) return getString(R.string.log_empty)
        return runCatching {
            val lines = log.readLines()
            if (lines.size > 300) lines.takeLast(300).joinToString("\n") else lines.joinToString("\n")
        }.getOrDefault(getString(R.string.log_empty))
    }

    private fun toast(msg: String) = Toast.makeText(requireContext(), msg, Toast.LENGTH_SHORT).show()
}
