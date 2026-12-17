package com.cforward.app

import android.content.Context
import android.content.res.ColorStateList
import android.os.Bundle
import android.view.View
import androidx.core.content.ContextCompat
import androidx.fragment.app.Fragment
import androidx.fragment.app.activityViewModels
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.repeatOnLifecycle
import com.cforward.app.databinding.FragmentOverviewBinding
import kotlinx.coroutines.launch
import java.util.Locale

/** Overview tab (minimal): status, toggle, current IP, good (verified) IPs. */
class OverviewFragment : Fragment(R.layout.fragment_overview) {

    private var _binding: FragmentOverviewBinding? = null
    private val binding get() = _binding!!
    private val vm: MainViewModel by activityViewModels()

    override fun onViewCreated(view: View, savedInstanceState: Bundle?) {
        _binding = FragmentOverviewBinding.bind(view)

        binding.btnToggle.setOnClickListener {
            val ctx = requireContext()
            if (vm.state.value.running) RelayControl.stop(ctx) else RelayControl.start(ctx)
        }

        viewLifecycleOwner.lifecycleScope.launch {
            viewLifecycleOwner.repeatOnLifecycle(Lifecycle.State.STARTED) {
                vm.state.collect { render(it) }
            }
        }
    }

    override fun onDestroyView() {
        super.onDestroyView()
        _binding = null
    }

    private fun render(s: UiState) {
        renderPillAndButton(s.running)
        val snap = s.snapshot
        if (snap == null) {
            renderStopped()
        } else {
            renderSnapshot(snap)
        }
    }

    private fun renderPillAndButton(running: Boolean) {
        if (running) {
            binding.pillState.text = getString(R.string.status_running)
            binding.pillState.backgroundTintList = ColorStateList.valueOf(color(R.color.ok))
            binding.btnToggle.text = getString(R.string.btn_stop)
            binding.btnToggle.backgroundTintList = ColorStateList.valueOf(color(R.color.error))
        } else {
            binding.pillState.text = getString(R.string.status_stopped)
            binding.pillState.backgroundTintList = ColorStateList.valueOf(color(R.color.gray))
            binding.btnToggle.text = getString(R.string.btn_start)
            binding.btnToggle.backgroundTintList = ColorStateList.valueOf(color(R.color.brand))
        }
    }

    private fun renderStopped() {
        val dash = getString(R.string.value_dash)
        binding.currentIp.text = dash
        binding.currentConns.text = ""
        binding.verifiedList.text = dash
        binding.goodIpsTitle.text = getString(R.string.section_good_ips, 0)
        binding.statsLine.text = ""
        val port = requireContext().getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE)
            .getInt("listen_port", 1234)
        binding.listenText.text = "127.0.0.1:$port"
    }

    private fun renderSnapshot(snap: StatusSnapshot) {
        // Current IP: the one carrying the most live connections; when idle, the
        // top verified IP (what the next connection will use).
        val counts = snap.activeIps.groupingBy { it }.eachCount()
        val current = counts.maxByOrNull { it.value }?.key ?: snap.verifiedIps.firstOrNull()?.ip
        binding.currentIp.text = current ?: getString(R.string.value_dash)
        binding.currentConns.text =
            if (current != null && counts.isNotEmpty()) getString(R.string.conn_now, counts[current] ?: 0) else ""

        binding.goodIpsTitle.text = getString(R.string.section_good_ips, snap.verifiedIps.size)
        binding.listenText.text = snap.listen.ifEmpty { "" }

        if (snap.verifiedIps.isEmpty()) {
            binding.verifiedList.text =
                if (snap.verifiedCount > 0) getString(R.string.good_ips_stale_core)
                else getString(R.string.good_ips_none)
        } else {
            val unit = getString(R.string.unit_runs)
            val sb = StringBuilder()
            for (e in snap.verifiedIps) {
                val mark = if (e.ip == current) "→ " else "  "
                sb.append(
                    String.format(
                        Locale.US, "%s%-15s %4.0fms  %d %s\n",
                        mark, e.ip, e.lat, e.successes, unit
                    )
                )
            }
            binding.verifiedList.text = sb.toString().trimEnd()
        }

        binding.statsLine.text = getString(
            R.string.stats_line, snap.poolSize, snap.conns,
            getString(if (snap.cfstRunning) R.string.cfst_running else R.string.cfst_idle)
        )
    }

    private fun color(id: Int): Int = ContextCompat.getColor(requireContext(), id)
}
