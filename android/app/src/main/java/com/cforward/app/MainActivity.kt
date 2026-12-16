package com.cforward.app

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import androidx.activity.viewModels
import androidx.appcompat.app.AppCompatActivity
import androidx.fragment.app.commit
import com.cforward.app.databinding.ActivityMainBinding

/**
 * Shell activity: toolbar + bottom navigation over three fragments
 * (Overview / Settings / Log). All fragments share one MainViewModel.
 */
class MainActivity : AppCompatActivity() {

    private lateinit var binding: ActivityMainBinding
    private val vm: MainViewModel by viewModels()
    private var currentTag: String? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        binding = ActivityMainBinding.inflate(layoutInflater)
        setContentView(binding.root)
        setSupportActionBar(binding.toolbar)

        binding.bottomNav.setOnItemSelectedListener { item ->
            showFragment(item.itemId)
            true
        }

        if (savedInstanceState == null) {
            binding.bottomNav.selectedItemId = R.id.nav_overview
            // Selecting an already-selected item does not fire the listener, so
            // make sure the initial fragment is actually shown.
            showFragment(R.id.nav_overview)
        } else {
            showFragment(binding.bottomNav.selectedItemId)
        }

        requestNotificationPermissionIfNeeded()

        // touch the view model so polling starts with the activity
        vm.state
    }

    private fun showFragment(itemId: Int): Boolean {
        val tag = when (itemId) {
            R.id.nav_settings -> TAG_SETTINGS
            R.id.nav_logs -> TAG_LOGS
            else -> TAG_OVERVIEW
        }
        if (tag == currentTag) return true

        val fm = supportFragmentManager
        fm.commit {
            setReorderingAllowed(true)
            for (t in listOf(TAG_OVERVIEW, TAG_SETTINGS, TAG_LOGS)) {
                fm.findFragmentByTag(t)?.let { hide(it) }
            }
            val existing = fm.findFragmentByTag(tag)
            if (existing != null) {
                show(existing)
            } else {
                add(
                    R.id.fragment_container,
                    when (tag) {
                        TAG_SETTINGS -> SettingsFragment()
                        TAG_LOGS -> LogsFragment()
                        else -> OverviewFragment()
                    },
                    tag
                )
            }
        }
        currentTag = tag
        return true
    }

    private fun requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        }
    }

    companion object {
        private const val TAG_OVERVIEW = "overview"
        private const val TAG_SETTINGS = "settings"
        private const val TAG_LOGS = "logs"
    }
}
